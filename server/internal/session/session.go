// Package session keeps each person's recent conversation, across
// connectors, until it goes idle (D-028). A session holds only what
// happened — the person's messages, the tool calls made and their real
// results, and the replies delivered — never the model's private chatter.
// Idle sessions are handed to an archive function and dropped.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/runyanjake/tobee/server/internal/llm"
)

// maxToolResultBytes caps each tool result kept in a session.
const maxToolResultBytes = 1000

// Limits bound a session (D-060). Idle ends the conversation. History is how
// much of it each turn is given. Live is how much is held before the oldest
// exchanges move to the transcript, until the session is back under History:
// what a turn can't be shown anyway is archived, the live file stays bounded,
// and the conversation keeps one transcript however long it runs.
type Limits struct {
	Idle    time.Duration
	History int // bytes, measured with llm.Size
	Live    int // bytes, measured with llm.Size; at least History
}

// Exchange is one turn: the person's message, everything tobee did, and how
// the turn ended.
type Exchange struct {
	At        time.Time     `json:"at"`
	Connector string        `json:"connector"`
	Channel   string        `json:"channel"`
	UserName  string        `json:"userName,omitempty"`
	Messages  []llm.Message `json:"messages"`
	Outcome   *Outcome      `json:"outcome,omitempty"`
}

// Outcome is what was tried and what came of it, written by code from the
// turn's own record (D-033). It goes to the transcript and to reflection.
// Later turns don't need it: the recorded reply already carries the action
// lines and the failures the person was shown (D-060).
type Outcome struct {
	Status   string   `json:"status"` // replied | no reply | parked
	Steps    int      `json:"steps"`
	Acted    []string `json:"acted,omitempty"` // "✅ memory_write: wrote …"
	Problems []string `json:"problems,omitempty"`
}

// Notable reports whether this outcome is worth recording: what was changed
// counts as much as what failed (D-036).
func (o *Outcome) Notable() bool {
	return o != nil && (len(o.Acted) > 0 || len(o.Problems) > 0 || o.Status != "replied")
}

type Session struct {
	Person     string     `json:"person"`
	Started    time.Time  `json:"started"`
	LastActive time.Time  `json:"lastActive"`
	Exchanges  []Exchange `json:"exchanges"`

	// Transcript is where this session's archived exchanges went, once any
	// have; the rest are appended to it, so one conversation stays one file.
	Transcript string `json:"transcript,omitempty"`
}

// ArchiveFunc appends exchanges to sess's transcript, starting one when
// sess.Transcript is empty, and returns the transcript's path. An error keeps
// the exchanges in the live session so a later archive retries them.
type ArchiveFunc func(sess *Session, part []Exchange) (string, error)

// ArchivedFunc is handed what left the live session, as a session holding
// only those exchanges. It runs on Run's goroutine, outside every lock, so a
// slow consumer (reflection calls the model) never holds up a turn.
type ArchivedFunc func(ctx context.Context, part *Session)

// Store is safe for concurrent use. Each person's session has its own lock,
// held across everything that reads or changes it, archiving included: a turn
// that arrives while that person's session is being archived waits its turn
// rather than racing it (D-060).
type Store struct {
	dir     string
	lim     Limits
	archive ArchiveFunc

	mu       sync.Mutex // guards the maps and archived, never a session's contents
	sessions map[string]*Session
	locks    map[string]*sync.Mutex
	archived []*Session
	consume  ArchivedFunc
}

// Open loads sessions saved under dir.
func Open(dir string, lim Limits, archive ArchiveFunc) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("session: mkdir: %w", err)
	}
	lim.Live = max(lim.Live, lim.History)
	s := &Store{dir: dir, lim: lim, archive: archive,
		sessions: map[string]*Session{}, locks: map[string]*sync.Mutex{}}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		var sess Session
		if err == nil {
			err = json.Unmarshal(b, &sess)
		}
		if err != nil || sess.Person == "" {
			slog.Warn("session: unreadable; skipping", "file", f, "err", err)
			continue
		}
		s.sessions[sess.Person] = &sess
	}
	return s, nil
}

// OnArchived sets what Run does with exchanges once they are archived.
func (s *Store) OnArchived(f ArchivedFunc) *Store {
	s.mu.Lock()
	s.consume = f
	s.mu.Unlock()
	return s
}

// History returns the person's live session as chat messages, newest
// exchanges kept whole until the History limit. An idle session is archived
// first, so a stale conversation never leaks into a new one.
func (s *Store) History(person string, now time.Time) []llm.Message {
	if person == "" {
		return nil
	}
	defer s.lock(person)()
	s.closeIfIdle(person, now)
	sess := s.get(person)
	if sess == nil {
		return nil
	}
	start := len(sess.Exchanges)
	size := 0
	for i := len(sess.Exchanges) - 1; i >= 0; i-- {
		n := llm.Size(sess.Exchanges[i].Messages)
		if size+n > s.lim.History && i < len(sess.Exchanges)-1 {
			break
		}
		size += n
		start = i
	}
	var out []llm.Message
	for _, ex := range sess.Exchanges[start:] {
		out = append(out, ex.Messages...)
	}
	return out
}

// Record appends an exchange to the person's session, starting one if needed,
// and archives the oldest exchanges once the session passes the Live limit.
func (s *Store) Record(person string, ex Exchange) {
	if person == "" || len(ex.Messages) == 0 {
		return
	}
	for i, m := range ex.Messages {
		if m.Role == llm.RoleTool {
			ex.Messages[i].Content = llm.Clip(m.Content, maxToolResultBytes)
		}
	}
	defer s.lock(person)()
	sess := s.get(person)
	if sess == nil {
		sess = &Session{Person: person, Started: ex.At}
		s.mu.Lock()
		s.sessions[person] = sess
		s.mu.Unlock()
	}
	sess.LastActive = ex.At
	sess.Exchanges = append(sess.Exchanges, ex)
	s.trim(sess)
	s.save(sess)
}

// Run archives idle sessions every interval until ctx is done, then hands
// what was archived to the OnArchived consumer.
func (s *Store) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	s.sweep(ctx, time.Now())
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.sweep(ctx, now)
		}
	}
}

func (s *Store) sweep(ctx context.Context, now time.Time) {
	s.mu.Lock()
	people := make([]string, 0, len(s.sessions))
	for p := range s.sessions {
		people = append(people, p)
	}
	s.mu.Unlock()
	for _, p := range people {
		unlock := s.lock(p)
		s.closeIfIdle(p, now)
		unlock()
	}

	s.mu.Lock()
	parts, consume := s.archived, s.consume
	s.archived = nil
	s.mu.Unlock()
	if consume == nil {
		return
	}
	for _, part := range parts {
		if ctx.Err() != nil {
			return
		}
		consume(ctx, part)
	}
}

// lock takes the person's lock and returns its release.
func (s *Store) lock(person string) func() {
	s.mu.Lock()
	l, ok := s.locks[person]
	if !ok {
		l = &sync.Mutex{}
		s.locks[person] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (s *Store) get(person string) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[person]
}

// closeIfIdle archives and drops the person's session once it has been idle
// for the Idle limit. The caller holds the person's lock, so no exchange can
// arrive between archiving the session and removing its file.
func (s *Store) closeIfIdle(person string, now time.Time) {
	sess := s.get(person)
	if sess == nil || now.Sub(sess.LastActive) < s.lim.Idle {
		return
	}
	if !s.archivePart(sess, len(sess.Exchanges)) {
		return // kept, file and all; the next sweep retries
	}
	s.mu.Lock()
	delete(s.sessions, person)
	s.mu.Unlock()
	if err := os.Remove(s.path(person)); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("session: remove failed", "person", person, "err", err)
	}
	slog.Info("session: closed", "person", person, "transcript", sess.Transcript,
		"started", sess.Started.Format(time.RFC3339))
}

// trim archives the oldest exchanges once the session passes the Live limit,
// down to what History would show, always keeping the newest exchange.
func (s *Store) trim(sess *Session) {
	size := 0
	for _, ex := range sess.Exchanges {
		size += llm.Size(ex.Messages)
	}
	if size <= s.lim.Live {
		return
	}
	cut := 0
	for cut < len(sess.Exchanges)-1 && size > s.lim.History {
		size -= llm.Size(sess.Exchanges[cut].Messages)
		cut++
	}
	if s.archivePart(sess, cut) {
		slog.Info("session: archived oldest", "person", sess.Person, "exchanges", cut,
			"transcript", sess.Transcript)
	}
}

// archivePart moves sess.Exchanges[:n] to the transcript and queues them for
// the OnArchived consumer. On failure nothing changes.
func (s *Store) archivePart(sess *Session, n int) bool {
	if n == 0 {
		return true
	}
	part := sess.Exchanges[:n:n]
	if s.archive != nil {
		path, err := s.archive(sess, part)
		if err != nil {
			slog.Error("session: archive failed; will retry", "person", sess.Person, "err", err)
			return false
		}
		sess.Transcript = path
	}
	sess.Exchanges = append([]Exchange(nil), sess.Exchanges[n:]...)
	s.mu.Lock()
	s.archived = append(s.archived, &Session{Person: sess.Person, Started: sess.Started,
		LastActive: part[len(part)-1].At, Exchanges: part, Transcript: sess.Transcript})
	s.mu.Unlock()
	return true
}

func (s *Store) save(sess *Session) {
	b, err := json.MarshalIndent(sess, "", "  ")
	if err == nil {
		err = writeAtomic(s.path(sess.Person), b)
	}
	if err != nil {
		slog.Warn("session: save failed; history is in memory only", "person", sess.Person, "err", err)
	}
}

func (s *Store) path(person string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		}
		return '_'
	}, person)
	return filepath.Join(s.dir, safe+".json")
}

func writeAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Header opens a transcript file. A conversation too long for one file
// continues in another, and says so.
func (sess *Session) Header(continued bool) string {
	title := sess.Started.Local().Format("2006-01-02 15:04 MST")
	if continued {
		title += " (continued)"
	}
	return fmt.Sprintf("# Conversation %s\n\nPerson: %s.\n", title, sess.Person)
}

// Markdown renders one exchange for the transcript: what was said and what
// was done, from the recorded messages only.
func (ex Exchange) Markdown() string {
	var b strings.Builder
	who := ex.UserName
	if who == "" {
		who = "user"
	}
	for _, m := range ex.Messages {
		switch {
		case m.Role == llm.RoleUser:
			fmt.Fprintf(&b, "\n**%s** (%s, %s): %s\n", who, ex.Connector, ex.At.Local().Format("15:04"), m.Content)
		case m.Role == llm.RoleAssistant && len(m.ToolCalls) > 0:
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "\n> called `%s` %s\n", tc.Function.Name, oneLine(tc.Function.Arguments))
			}
		case m.Role == llm.RoleAssistant:
			fmt.Fprintf(&b, "\n**tobee**: %s\n", m.Content)
		case m.Role == llm.RoleTool:
			fmt.Fprintf(&b, "> result: %s\n", oneLine(m.Content))
		}
	}
	// What was changed and what went wrong are both part of the record: a
	// transcript that only shows the reply teaches the wrong lesson when the
	// reply was wrong, and loses what was written (D-033, D-036).
	if o := ex.Outcome; o.Notable() {
		fmt.Fprintf(&b, "\n> outcome: %s after %d step%s\n", o.Status, o.Steps, plural(o.Steps))
		for _, a := range o.Acted {
			fmt.Fprintf(&b, "> did: %s\n", a)
		}
		for _, p := range o.Problems {
			fmt.Fprintf(&b, "> failed: %s\n", p)
		}
	}
	return b.String()
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func oneLine(s string) string {
	return llm.Clip(strings.Join(strings.Fields(s), " "), 300)
}

// Rekey moves a saved session from one person key to another before Open
// loads it, rewriting its transcript path from oldDir to newDir. It is for
// the one-time import of env-linked people as users (D-059); a missing
// session is not an error.
func Rekey(dir, from, to, oldDir, newDir string) error {
	s := &Store{dir: dir}
	src := s.path(from)
	b, err := os.ReadFile(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("session: rekey: %w", err)
	}
	var sess Session
	if err := json.Unmarshal(b, &sess); err != nil {
		return fmt.Errorf("session: rekey %s: %w", src, err)
	}
	if _, err := os.Stat(s.path(to)); err == nil {
		return fmt.Errorf("session: rekey: %s already has a session", to)
	}
	sess.Person = to
	if rest, ok := strings.CutPrefix(sess.Transcript, oldDir+"/"); ok {
		sess.Transcript = newDir + "/" + rest
	}
	if b, err = json.Marshal(&sess); err != nil {
		return err
	}
	if err := writeAtomic(s.path(to), b); err != nil {
		return fmt.Errorf("session: rekey: %w", err)
	}
	return os.Remove(src)
}
