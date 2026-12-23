package authz

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
)

func setup(t *testing.T) (*users.Service, *Admission) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "tobee.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &users.Service{DB: db, DefaultTimezone: "UTC"}, NewAdmission(users.NewDirectory(db))
}

func msg(account string) event.Event {
	return event.Event{Kind: event.KindMessage, Origin: event.Address{Connector: "discord"}, Actor: event.Actor{ID: account}}
}

func TestAdmitRefusesUnknownAndDisabledAccounts(t *testing.T) {
	svc, a := setup(t)
	ctx := context.Background()
	u, err := svc.Create(ctx, users.NewUser{Login: "jake"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Link(ctx, u.ID, "discord", "123"); err != nil {
		t.Fatal(err)
	}

	if id, ok := a.Admit(ctx, msg("123")); !ok || id != u.ID {
		t.Fatalf("linked account: %q, %v", id, ok)
	}
	if _, ok := a.Admit(ctx, msg("999")); ok {
		t.Fatal("unlinked account admitted")
	}
	if a.Known(ctx, "discord", "999") || !a.Known(ctx, "Discord", "123") {
		t.Fatal("Known() disagrees with the links")
	}

	if err := svc.SetStatus(ctx, u.ID, store.StatusDisabled); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.Admit(ctx, msg("123")); ok {
		t.Fatal("disabled user admitted")
	}
	if a.Known(ctx, "discord", "123") {
		t.Fatal("disabled user known")
	}
}

func TestAdmitRateLimitsMessagesPerUser(t *testing.T) {
	svc, a := setup(t)
	ctx := context.Background()
	u, _ := svc.Create(ctx, users.NewUser{Login: "jake"})
	svc.Link(ctx, u.ID, "discord", "123")
	set := u.Settings
	set.TurnsPerHour = 2
	if _, err := svc.Update(ctx, u.ID, u.Version, set); err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return clock }

	for i := range 2 {
		if _, ok := a.Admit(ctx, msg("123")); !ok {
			t.Fatalf("message %d refused under the limit", i+1)
		}
	}
	if _, ok := a.Admit(ctx, msg("123")); ok {
		t.Fatal("third message in the hour admitted")
	}
	timer := msg("123")
	timer.Kind = event.KindTimer
	if _, ok := a.Admit(ctx, timer); !ok {
		t.Fatal("a reminder firing was rate limited")
	}

	clock = clock.Add(time.Hour)
	if _, ok := a.Admit(ctx, msg("123")); !ok {
		t.Fatal("limit did not reset after an hour")
	}
}
