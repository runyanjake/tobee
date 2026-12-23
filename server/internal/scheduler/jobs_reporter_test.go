package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/runyanjake/tobee/internal/scope"
)

func asUser(id string) context.Context {
	return scope.With(context.Background(), scope.UserScope{Connector: "discord", User: "acct", Person: id, Channel: "c1"})
}

func TestSummaryIsSilentAboutPendingReminders(t *testing.T) {
	db := openDB(t)
	u := newUser(t, db, "a@example.com", "UTC")
	m := NewJobManager(db, nil)
	for _, p := range []string{"Text Darren about basketball", "Water the plants"} {
		if _, err := m.Create(context.Background(), Job{
			UserID: u, Prompt: p, At: time.Now().Add(time.Hour),
			Connector: "discord", Channel: "c1", Account: "acct",
		}); err != nil {
			t.Fatal(err)
		}
	}

	full, summary := m.Reporter().Render(asUser(u), time.Time{})
	if summary != "" {
		t.Fatalf("summary = %q, want empty: nothing has happened, two things are merely waiting", summary)
	}

	if !strings.Contains(full, "Waiting:") {
		t.Fatalf("report lost its Waiting section:\n%s", full)
	}
	for _, want := range []string{"Text Darren about basketball", "Water the plants"} {
		if !strings.Contains(full, want) {
			t.Fatalf("report missing %q:\n%s", want, full)
		}
	}
}

func TestSummaryReportsRemindersThatFired(t *testing.T) {
	m := NewJobManager(openDB(t), nil)

	m.recent[0] = firedJobEvent{ID: "j-1", UserID: "u-1", Name: "basketball", At: time.Now(), OneShot: true}
	m.head = 1

	_, summary := m.Reporter().Render(asUser("u-1"), time.Time{})
	if !strings.Contains(summary, "1 reminder of yours went off") {
		t.Fatalf("summary = %q, want the fired reminder reported", summary)
	}
	if _, other := m.Reporter().Render(asUser("u-2"), time.Time{}); other != "" {
		t.Fatalf("another user's summary = %q, want nothing", other)
	}
}

func TestReportShowsOnlyTheRequestingUsersReminders(t *testing.T) {
	db := openDB(t)
	a := newUser(t, db, "a@example.com", "UTC")
	b := newUser(t, db, "b@example.com", "UTC")
	m := NewJobManager(db, nil)
	for user, p := range map[string]string{a: "Water the plants", b: "Call the dentist"} {
		if _, err := m.Create(context.Background(), Job{
			UserID: user, Prompt: p, At: time.Now().Add(time.Hour), Connector: "discord", Channel: "c1",
		}); err != nil {
			t.Fatal(err)
		}
	}

	full, _ := m.Reporter().Render(asUser(a), time.Time{})
	if !strings.Contains(full, "Water the plants") || strings.Contains(full, "Call the dentist") {
		t.Fatalf("report for a:\n%s", full)
	}
	full, _ = m.Reporter().Render(context.Background(), time.Time{})
	if strings.Contains(full, "Water the plants") || strings.Contains(full, "Call the dentist") {
		t.Fatalf("a report with no user listed reminders:\n%s", full)
	}
}
