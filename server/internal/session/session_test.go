package session

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/runyanjake/tobee/server/internal/llm"
)

func exchange(at time.Time, user, reply string) Exchange {
	return Exchange{At: at, Connector: "discord", UserName: "jake", Messages: []llm.Message{
		{Role: llm.RoleUser, Content: user},
		{Role: llm.RoleAssistant, Content: reply},
	}}
}

func limits(idle time.Duration) Limits {
	return Limits{Idle: idle, History: 16 * 1024, Live: 64 * 1024}
}

// archiveTo collects what was archived, as one transcript per session.
func archiveTo(got *[][]Exchange) ArchiveFunc {
	return func(sess *Session, part []Exchange) (string, error) {
		*got = append(*got, part)
		return "transcript.md", nil
	}
}

func TestHistoryAndIdleArchive(t *testing.T) {
	var archived [][]Exchange
	s, err := Open(t.TempDir(), limits(10*time.Minute), archiveTo(&archived))
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	s.Record("jake", exchange(t0, "hi", "hey"))
	s.Record("jake", exchange(t0.Add(time.Minute), "list files", "a.md"))

	if got := s.History("jake", t0.Add(5*time.Minute)); len(got) != 4 || got[2].Content != "list files" {
		t.Fatalf("History = %+v", got)
	}
	if got := s.History("someone-else", t0); got != nil {
		t.Fatalf("another person saw history: %+v", got)
	}
	// Idle past the timeout: archived and gone, so a new conversation starts clean.
	if got := s.History("jake", t0.Add(12*time.Minute)); got != nil {
		t.Fatalf("stale history returned: %+v", got)
	}
	if len(archived) != 1 || len(archived[0]) != 2 {
		t.Fatalf("archived = %+v", archived)
	}
}

// A restart keeps live sessions; the sweep archives them once idle.
func TestSessionsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir, limits(time.Hour), nil)
	s.Record("jake", exchange(time.Now(), "hi", "hey"))

	s2, err := Open(dir, limits(time.Hour), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := s2.History("jake", time.Now()); len(got) != 2 {
		t.Fatalf("history after reopen = %+v", got)
	}
}

func TestHistoryKeepsNewestWithinBudget(t *testing.T) {
	s, _ := Open(t.TempDir(), limits(time.Hour), nil)
	now := time.Now()
	big := strings.Repeat("x", 16*1024/2)
	s.Record("jake", exchange(now, "first "+big, "ok"))
	s.Record("jake", exchange(now, "second "+big, "ok"))
	s.Record("jake", exchange(now, "third", "ok"))
	got := s.History("jake", now)
	if strings.HasPrefix(got[0].Content, "first") || got[len(got)-2].Content != "third" {
		t.Fatalf("history did not keep the newest exchanges: %d messages, first %.10q", len(got), got[0].Content)
	}
}

// A session past the Live limit moves its oldest exchanges to the transcript,
// down to what History shows, and keeps going: one transcript, bounded file.
func TestLiveSessionArchivesItsOldestExchanges(t *testing.T) {
	var archived [][]Exchange
	dir := t.TempDir()
	s, _ := Open(dir, Limits{Idle: time.Hour, History: 100, Live: 300}, archiveTo(&archived))
	now := time.Now()
	for i := 0; i < 6; i++ {
		s.Record("jake", exchange(now, strings.Repeat("x", 50), "ok"))
	}
	if len(archived) != 1 {
		t.Fatalf("archived %d times, want once", len(archived))
	}
	// 6 × 52 bytes passed 300 on the sixth; it trims to under 100: one kept.
	if len(archived[0]) != 5 {
		t.Fatalf("archived %d exchanges, want 5", len(archived[0]))
	}
	if got := s.History("jake", now); len(got) != 2 {
		t.Fatalf("live history = %d messages, want the newest exchange", len(got))
	}
	// The path is kept, so the rest of the conversation joins the same file.
	reopened, _ := Open(dir, Limits{Idle: time.Hour, History: 100, Live: 300}, nil)
	if sess := reopened.get("jake"); sess == nil || sess.Transcript != "transcript.md" {
		t.Fatalf("transcript path not saved with the session: %+v", sess)
	}
}

// A message arriving while the person's session is being archived waits for
// the archive, then starts a new session whose file survives (D-060). Before
// the per-person lock, the archive removed the newer session's file.
func TestRecordDuringArchiveIsKept(t *testing.T) {
	dir := t.TempDir()
	entered, release := make(chan struct{}), make(chan struct{})
	s, _ := Open(dir, limits(time.Minute), func(*Session, []Exchange) (string, error) {
		close(entered)
		<-release
		return "t.md", nil
	})
	t0 := time.Now().Add(-time.Hour)
	s.Record("jake", exchange(t0, "old", "ok"))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); s.sweep(context.Background(), time.Now()) }()
	<-entered

	recorded := make(chan struct{})
	go func() { s.Record("jake", exchange(time.Now(), "new", "ok")); close(recorded) }()
	select {
	case <-recorded:
		t.Fatal("Record ran while the session was being archived")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	<-recorded

	if _, err := os.Stat(s.path("jake")); err != nil {
		t.Fatalf("the new session's file is gone: %v", err)
	}
	if got := s.History("jake", time.Now()); len(got) != 2 || got[0].Content != "new" {
		t.Fatalf("history = %+v, want only the new exchange", got)
	}
}

// A failed archive changes nothing; the next sweep retries the same exchanges.
func TestFailedArchiveKeepsTheSession(t *testing.T) {
	fail := true
	var archived [][]Exchange
	s, _ := Open(t.TempDir(), limits(time.Minute), func(sess *Session, part []Exchange) (string, error) {
		if fail {
			return "", os.ErrPermission
		}
		archived = append(archived, part)
		return "t.md", nil
	})
	t0 := time.Now().Add(-time.Hour)
	s.Record("jake", exchange(t0, "old", "ok"))
	s.sweep(context.Background(), time.Now())
	if s.get("jake") == nil {
		t.Fatal("session dropped after a failed archive")
	}
	fail = false
	s.sweep(context.Background(), time.Now())
	if s.get("jake") != nil || len(archived) != 1 || len(archived[0]) != 1 {
		t.Fatalf("retry did not archive: live=%v archived=%+v", s.get("jake") != nil, archived)
	}
}

// What was archived goes to the consumer from the sweep, never from History,
// so a turn never waits on reflection (D-060).
func TestArchivedPartsReachTheConsumerFromTheSweep(t *testing.T) {
	var got []*Session
	s, _ := Open(t.TempDir(), limits(time.Minute), func(*Session, []Exchange) (string, error) { return "t.md", nil })
	s.OnArchived(func(_ context.Context, part *Session) { got = append(got, part) })
	t0 := time.Now().Add(-time.Hour)
	s.Record("jake", exchange(t0, "old", "ok"))

	s.History("jake", time.Now()) // archives inline
	if len(got) != 0 {
		t.Fatal("History ran the consumer")
	}
	s.sweep(context.Background(), time.Now())
	if len(got) != 1 || got[0].Person != "jake" || len(got[0].Exchanges) != 1 || got[0].Transcript != "t.md" {
		t.Fatalf("consumer got %+v", got)
	}
}

func TestToolResultsAreCutOnARuneBoundary(t *testing.T) {
	s, _ := Open(t.TempDir(), limits(time.Hour), nil)
	body := strings.Repeat("a", maxToolResultBytes-1) + "é"
	s.Record("jake", Exchange{At: time.Now(), Messages: []llm.Message{{Role: llm.RoleTool, Content: body}}})
	got := s.History("jake", time.Now())[0].Content
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "…[truncated]") {
		t.Fatalf("clipped result = %q", got[len(got)-20:])
	}
}

func TestMarkdownShowsWhatHappened(t *testing.T) {
	sess := &Session{Person: "jake", Started: time.Now()}
	ex := Exchange{
		Connector: "discord", UserName: "jake", At: time.Now(),
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: "delete a.md"},
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{Function: llm.FunctionCall{Name: "memory_delete", Arguments: `{"uris":["memory://user/a.md"]}`}}}},
			{Role: llm.RoleTool, Content: "deleted memory://user/a.md"},
			{Role: llm.RoleAssistant, Content: "Deleted."},
		},
		Outcome: &Outcome{Status: "replied", Steps: 2, Acted: []string{"✅ memory_delete: deleted"}},
	}
	md := sess.Header(false) + ex.Markdown()
	for _, want := range []string{"# Conversation", "Person: jake.", "**jake** (discord", "delete a.md",
		"called `memory_delete`", "result: deleted memory://user/a.md", "**tobee**: Deleted.", "> did: ✅ memory_delete"} {
		if !strings.Contains(md, want) {
			t.Fatalf("markdown missing %q:\n%s", want, md)
		}
	}
	if !strings.Contains(sess.Header(true), "(continued)") {
		t.Fatal("a continuation header doesn't say so")
	}
}
