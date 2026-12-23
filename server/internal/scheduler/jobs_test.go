package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runyanjake/tobee/internal/event"
)

func fixedZone(loc *time.Location) Zone {
	return func(context.Context, string) *time.Location { return loc }
}

func TestJobsSurviveARestartUnderTheirUser(t *testing.T) {
	db := openDB(t)
	u := newUser(t, db, "a@example.com", "UTC")
	ctx := context.Background()
	m := NewJobManager(db, nil)
	j, err := m.Create(ctx, Job{UserID: u, Prompt: "water the plants", At: time.Now().Add(time.Hour), Connector: "discord", Channel: "c1"})
	if err != nil {
		t.Fatal(err)
	}

	again := NewJobManager(db, nil)
	if err := again.Load(); err != nil {
		t.Fatal(err)
	}
	got := again.ForUser(u)
	if len(got) != 1 || got[0].ID != j.ID || got[0].UserID != u {
		t.Fatalf("after reload ForUser = %+v, want %s", got, j.ID)
	}
}

func TestCreateRequiresAUser(t *testing.T) {
	m := NewJobManager(openDB(t), nil)
	if _, err := m.Create(context.Background(), Job{Prompt: "x", At: time.Now().Add(time.Hour), Connector: "discord", Channel: "c1"}); err == nil {
		t.Fatal("a job with no user was created")
	}
}

func TestAnotherUserCannotUpdateOrCancel(t *testing.T) {
	db := openDB(t)
	a := newUser(t, db, "a@example.com", "UTC")
	b := newUser(t, db, "b@example.com", "UTC")
	ctx := context.Background()
	m := NewJobManager(db, nil)
	j, err := m.Create(ctx, Job{UserID: a, Prompt: "water the plants", At: time.Now().Add(time.Hour), Connector: "discord", Channel: "c1"})
	if err != nil {
		t.Fatal(err)
	}

	prompt := "hijacked"
	if _, err := m.Update(ctx, b, j.ID, JobPatch{Prompt: &prompt}); err == nil {
		t.Fatal("b updated a's reminder")
	}
	if err := m.Cancel(ctx, b, j.ID); err != nil {
		t.Fatal(err)
	}
	got := m.ForUser(a)
	if len(got) != 1 || got[0].Prompt != "water the plants" {
		t.Fatalf("a's reminder after b's attempts = %+v", got)
	}
	stored, _ := db.For(a).Jobs(ctx)
	if len(stored) != 1 {
		t.Fatalf("a's stored reminders = %+v", stored)
	}
}

func TestFireAddressesTheUserAndPingsTheAccount(t *testing.T) {
	db := openDB(t)
	u := newUser(t, db, "a@example.com", "UTC")
	ctx := context.Background()
	m := NewJobManager(db, nil)
	j, err := m.Create(ctx, Job{UserID: u, Prompt: "stretch", At: time.Now().Add(time.Hour),
		Connector: "discord", Channel: "c1", Account: "264301820258680834", AccountName: "jake"})
	if err != nil {
		t.Fatal(err)
	}
	var got event.Event
	m.emit = func(ev event.Event) { got = ev }
	m.fire(j.ID)

	if got.Actor.Person != u || got.Actor.ID != "264301820258680834" || got.Origin.Channel != "c1" {
		t.Fatalf("fired event = %+v", got)
	}
	if left, _ := db.For(u).Jobs(ctx); len(left) != 0 {
		t.Fatalf("a fired one-shot is still stored: %+v", left)
	}
}

func TestRecurringJobsRunInTheUsersZone(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Skipf("zoneinfo unavailable: %v", err)
	}
	db := openDB(t)
	u := newUser(t, db, "a@example.com", "Asia/Tokyo")
	m := NewJobManager(db, fixedZone(tokyo))
	j, err := m.Create(context.Background(), Job{UserID: u, Prompt: "standup", Cron: "0 9 * * *", Connector: "discord", Channel: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	if j.Timezone != "Asia/Tokyo" {
		t.Fatalf("timezone = %q, want Asia/Tokyo", j.Timezone)
	}
	sched, err := cronParser.Parse(cronSpec(j))
	if err != nil {
		t.Fatal(err)
	}
	next := sched.Next(time.Now()).In(tokyo)
	if next.Hour() != 9 || next.Minute() != 0 {
		t.Fatalf("next fire = %s, want 09:00 in Tokyo", next)
	}
}

func writeLegacy(t *testing.T, dir, name string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyImportAttributesByLinkedAccount(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	u := newUser(t, db, "a@example.com", "UTC")
	if _, err := db.Admin().Link(ctx, u, "discord", "111"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	future := time.Now().Add(time.Hour)
	writeLegacy(t, dir, "j-aaaa0001.json", map[string]any{"id": "j-aaaa0001", "prompt": "water", "at": future,
		"integration": "discord", "channel": "c1", "user": "111", "userName": "jake", "createdAt": time.Now()})
	writeLegacy(t, dir, "j-aaaa0002.json", map[string]any{"id": "j-aaaa0002", "prompt": "lost", "at": future,
		"integration": "discord", "channel": "c1", "user": "999"})
	writeLegacy(t, dir, "j-aaaa0003.json", map[string]any{"id": "j-aaaa0003", "prompt": "gone", "at": time.Now().Add(-time.Hour),
		"integration": "discord", "channel": "c1", "user": "111"})

	plan, err := PlanLegacy(ctx, db, dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Import) != 1 || len(plan.Orphans) != 1 || len(plan.Expired) != 1 {
		t.Fatalf("plan:\n%s", plan)
	}
	if !strings.Contains(plan.String(), "j-aaaa0002.json") || !strings.Contains(plan.String(), "not linked") {
		t.Fatalf("dry run doesn't name the orphan:\n%s", plan)
	}

	legacy := filepath.Join(t.TempDir(), "legacy")
	if _, err := ApplyLegacy(ctx, db, plan, LegacyApply{MoveTo: legacy}); !errors.Is(err, ErrLegacyOrphans) {
		t.Fatalf("apply with an orphan = %v, want ErrLegacyOrphans", err)
	}
	if jobs, _ := db.Admin().Jobs(ctx); len(jobs) != 0 {
		t.Fatalf("a refused import still imported %+v", jobs)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.json")); len(left) != 3 {
		t.Fatalf("a refused import moved files: %v", left)
	}

	added, err := ApplyLegacy(ctx, db, plan, LegacyApply{MoveTo: legacy, SkipOrphans: true})
	if err != nil || added != 1 {
		t.Fatalf("apply skipping orphans = %d, %v", added, err)
	}
	jobs, _ := db.For(u).Jobs(ctx)
	if len(jobs) != 1 || jobs[0].ID != "j-aaaa0001" || jobs[0].Account != "111" || jobs[0].AccountName != "jake" {
		t.Fatalf("imported = %+v", jobs)
	}
	if moved, _ := filepath.Glob(filepath.Join(legacy, "*.json")); len(moved) != 3 {
		t.Fatalf("moved files = %v, want all three kept", moved)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("emptied legacy dir still present: %v", err)
	}
}
