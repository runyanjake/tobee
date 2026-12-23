package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/server/internal/ingest"
)

const firedJobRingSize = 32

type Job = store.Job

type Zone func(ctx context.Context, userID string) *time.Location

type JobManager struct {
	db   *store.DB
	zone Zone
	cron *cron.Cron

	mu      sync.Mutex
	emit    ingest.Emit
	entries map[string]canceler
	jobs    map[string]Job
	recent  []firedJobEvent
	head    int
	filled  bool
	loaded  bool
}

type firedJobEvent struct {
	ID      string
	UserID  string
	Name    string
	At      time.Time
	OneShot bool
}

type canceler interface{ cancel() }

type cronEntry struct {
	c  *cron.Cron
	id cron.EntryID
}

func (e cronEntry) cancel() { e.c.Remove(e.id) }

type timerEntry struct {
	t *time.Timer
}

func (e timerEntry) cancel() { e.t.Stop() }

var cronParser = cron.NewParser(
	cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor,
)

// A nil zone shows every time in the instance zone.
func NewJobManager(db *store.DB, zone Zone) *JobManager {
	return &JobManager{
		db:      db,
		zone:    zone,
		cron:    cron.New(cron.WithParser(cronParser)),
		entries: make(map[string]canceler),
		jobs:    make(map[string]Job),
		recent:  make([]firedJobEvent, firedJobRingSize),
	}
}

func (m *JobManager) Name() string { return "schedule" }

func (m *JobManager) Zone(ctx context.Context, userID string) *time.Location {
	if m.zone != nil {
		if loc := m.zone(ctx, userID); loc != nil {
			return loc
		}
	}
	return time.Local
}

func (m *JobManager) Load() error {
	m.mu.Lock()
	if m.loaded {
		m.mu.Unlock()
		return nil
	}
	m.loaded = true
	m.mu.Unlock()

	ctx := context.Background()
	jobs, err := m.db.Admin().Jobs(ctx)
	if err != nil {
		return fmt.Errorf("jobs: load: %w", err)
	}
	now := time.Now()
	loaded, dropped := 0, 0
	for _, j := range jobs {
		if !j.IsRecurring() && !j.At.IsZero() && j.At.Before(now) {
			_ = m.db.For(j.UserID).DeleteJob(ctx, j.ID)
			dropped++
			continue
		}
		if err := m.schedule(j); err != nil {
			slog.Warn("jobs: replay schedule failed", "id", j.ID, "err", err)
			continue
		}
		loaded++
	}
	slog.Info("jobs: loaded", "loaded", loaded, "skippedMissed", dropped)
	return nil
}

func (m *JobManager) Run(ctx context.Context, emit ingest.Emit) error {
	if err := m.Load(); err != nil {
		return err
	}
	m.mu.Lock()
	m.emit = emit
	m.mu.Unlock()
	m.cron.Start()
	slog.Info("jobs: running")

	<-ctx.Done()

	stopCtx := m.cron.Stop()
	<-stopCtx.Done()
	m.mu.Lock()
	m.emit = nil
	m.mu.Unlock()
	slog.Info("jobs: stopped")
	return nil
}

func (m *JobManager) Create(ctx context.Context, j Job) (Job, error) {
	if j.UserID == "" {
		return Job{}, fmt.Errorf("jobs: a reminder needs a user")
	}
	if err := validate(&j); err != nil {
		return Job{}, err
	}
	if j.ID == "" {
		j.ID = NewJobID()
	}
	if j.CreatedAt.IsZero() {
		j.CreatedAt = time.Now()
	}
	j.Timezone = m.Zone(ctx, j.UserID).String()
	h := m.db.For(j.UserID)
	if err := h.SaveJob(ctx, j); err != nil {
		return Job{}, fmt.Errorf("jobs: save: %w", err)
	}
	if err := m.schedule(j); err != nil {
		_ = h.DeleteJob(ctx, j.ID)
		return Job{}, err
	}
	slog.Info("jobs: created", "id", j.ID, "user", j.UserID, "name", j.Name,
		"cron", j.Cron, "at", j.At, "connector", j.Connector, "channel", j.Channel)
	return j, nil
}

type JobPatch struct {
	At     *time.Time
	Cron   *string
	Prompt *string
	Name   *string
}

func (m *JobManager) owned(userID, id string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || userID == "" || j.UserID != userID {
		return Job{}, false
	}
	return j, true
}

func (m *JobManager) Update(ctx context.Context, userID, id string, p JobPatch) (Job, error) {
	j, ok := m.owned(userID, id)
	if !ok {
		return Job{}, fmt.Errorf("jobs: no reminder with id %q", id)
	}

	// Validate a patched copy first, so a bad change leaves the existing reminder
	// running.
	next := j
	if p.Prompt != nil {
		next.Prompt = strings.TrimSpace(*p.Prompt)
	}
	if p.Name != nil {
		next.Name = strings.TrimSpace(*p.Name)
	}

	if p.At != nil {
		next.At, next.Cron = *p.At, ""
	}
	if p.Cron != nil {
		next.Cron, next.At = strings.TrimSpace(*p.Cron), time.Time{}
		next.Timezone = m.Zone(ctx, userID).String()
	}
	if err := validate(&next); err != nil {
		return Job{}, err
	}
	if err := m.db.For(userID).SaveJob(ctx, next); err != nil {
		return Job{}, fmt.Errorf("jobs: save: %w", err)
	}

	if err := m.schedule(next); err != nil {
		return Job{}, err
	}
	slog.Info("jobs: updated", "id", next.ID, "user", userID, "name", next.Name,
		"cron", next.Cron, "at", next.At)
	return next, nil
}

// An unknown id is not an error: it may have raced a one-shot's self-cleanup.
// Another user's id is treated the same, so a cancel can't reveal it exists.
func (m *JobManager) Cancel(ctx context.Context, userID, id string) error {
	if _, ok := m.owned(userID, id); !ok {
		return nil
	}
	m.mu.Lock()
	if e, ok := m.entries[id]; ok {
		e.cancel()
		delete(m.entries, id)
	}
	delete(m.jobs, id)
	m.mu.Unlock()
	if err := m.db.For(userID).DeleteJob(ctx, id); err != nil {
		return err
	}
	slog.Info("jobs: cancelled", "id", id, "user", userID)
	return nil
}

func (m *JobManager) ForUser(userID string) []Job {
	if userID == "" {
		return nil
	}
	m.mu.Lock()
	var out []Job
	for _, j := range m.jobs {
		if j.UserID == userID {
			out = append(out, j)
		}
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, k int) bool {
		a, b := m.NextFire(out[i]), m.NextFire(out[k])
		if a.IsZero() != b.IsZero() {
			return b.IsZero()
		}
		if !a.Equal(b) {
			return a.Before(b)
		}
		return out[i].ID < out[k].ID
	})
	return out
}

func (m *JobManager) schedule(j Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if prev, ok := m.entries[j.ID]; ok {
		prev.cancel()
		delete(m.entries, j.ID)
	}

	if j.IsRecurring() {
		id, err := m.cron.AddFunc(cronSpec(j), func() { m.fire(j.ID) })
		if err != nil {
			return fmt.Errorf("jobs: bad cron %q: %w", j.Cron, err)
		}
		m.entries[j.ID] = cronEntry{c: m.cron, id: id}
	} else {
		d := time.Until(j.At)
		if d < 0 {
			return fmt.Errorf("jobs: one-shot time %s already passed", j.At.Format(time.RFC3339))
		}
		t := time.AfterFunc(d, func() { m.fire(j.ID) })
		m.entries[j.ID] = timerEntry{t: t}
	}
	m.jobs[j.ID] = j
	return nil
}

func (m *JobManager) fire(id string) {
	m.mu.Lock()
	j, ok := m.jobs[id]
	emit := m.emit
	m.mu.Unlock()
	if !ok {
		return
	}

	if emit == nil {
		slog.Warn("jobs: fired while the schedule source is stopped; skipped", "id", j.ID)
		return
	}
	now := time.Now()
	emit(event.Event{
		ID:       j.ID + "@" + strconv.FormatInt(now.Unix(), 10),
		Source:   m.Name(),
		Kind:     event.KindTimer,
		Actor:    event.Actor{ID: j.Account, Name: j.AccountName, Person: j.UserID},
		Origin:   event.Address{Connector: j.Connector, Channel: j.Channel, Thread: j.Thread},
		Content:  formatPrompt(j),
		Received: now,
	})
	slog.Info("jobs: fired", "id", j.ID, "name", j.Name, "recurring", j.IsRecurring())

	m.mu.Lock()
	m.recent[m.head] = firedJobEvent{
		ID: j.ID, UserID: j.UserID, Name: j.Name, At: now, OneShot: !j.IsRecurring(),
	}
	m.head = (m.head + 1) % len(m.recent)
	if m.head == 0 {
		m.filled = true
	}
	if !j.IsRecurring() {
		if entry, ok := m.entries[j.ID]; ok {
			entry.cancel()
			delete(m.entries, j.ID)
		}
		delete(m.jobs, j.ID)
	}
	m.mu.Unlock()

	if !j.IsRecurring() {
		if err := m.db.For(j.UserID).DeleteJob(context.Background(), j.ID); err != nil {
			slog.Warn("jobs: post-fire cleanup failed", "id", j.ID, "err", err)
		}
	}
}

// Cron fields are read in the zone the reminder was set in, not the instance's.
func cronSpec(j Job) string {
	if j.Timezone == "" || strings.HasPrefix(j.Cron, "TZ=") || strings.HasPrefix(j.Cron, "CRON_TZ=") {
		return j.Cron
	}
	return "CRON_TZ=" + j.Timezone + " " + j.Cron
}

func formatPrompt(j Job) string {
	label := j.Name
	if label == "" {
		label = j.ID
	}
	return fmt.Sprintf("[reminder due: %s] %s", label, j.Prompt)
}

func validate(j *Job) error {
	if j.Prompt == "" {
		return fmt.Errorf("jobs: prompt is required")
	}
	if j.Connector == "" || j.Channel == "" {
		return fmt.Errorf("jobs: connector and channel are required (the fired event routes back here)")
	}
	hasCron := j.Cron != ""
	hasAt := !j.At.IsZero()
	if hasCron == hasAt {
		return fmt.Errorf(`jobs: exactly one of "cron" or "at" must be set`)
	}
	if hasCron {
		if _, err := cronParser.Parse(j.Cron); err != nil {
			return fmt.Errorf("jobs: invalid cron %q: %w", j.Cron, err)
		}
	}
	return nil
}

func (m *JobManager) snapshotRecent() []firedJobEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.head
	if m.filled {
		n = len(m.recent)
	}
	out := make([]firedJobEvent, 0, n)
	if m.filled {
		for i := 0; i < len(m.recent); i++ {
			out = append(out, m.recent[(m.head+i)%len(m.recent)])
		}
	} else {
		out = append(out, m.recent[:m.head]...)
	}
	return out
}

func (m *JobManager) NextFire(j Job) time.Time {
	if !j.IsRecurring() {
		return j.At
	}
	m.mu.Lock()
	entry, ok := m.entries[j.ID]
	m.mu.Unlock()
	if !ok {
		return time.Time{}
	}
	ce, ok := entry.(cronEntry)
	if !ok {
		return time.Time{}
	}
	return m.cron.Entry(ce.id).Next
}
