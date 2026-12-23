package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
)

func usersFixture(t *testing.T) (*users.Service, store.User) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "tobee.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := &users.Service{DB: db, DefaultTimezone: "UTC"}
	u, err := svc.Create(context.Background(), users.NewUser{Email: "jake@example.com", FirstName: "Jake"})
	if err != nil {
		t.Fatal(err)
	}
	return svc, u
}

func TestTurnUsesTheUsersCurrentTimezone(t *testing.T) {
	svc, u := usersFixture(t)
	h := newHarness(t)
	h.rt.WithUsers(users.NewDirectory(svc.DB))
	ev := chatEvent("e1", "what time is it", "")
	ev.Actor.Person = u.ID

	h.llm.script(call{name: "reply", args: `{"spoken":"Noon."}`})
	h.runNext(t, ev)
	if sys := h.llm.requests[0][0].Content; !strings.Contains(sys, "tz=UTC") {
		t.Fatalf("first turn not in UTC:\n%s", sys)
	}

	set := u.Settings
	set.Timezone = "Asia/Tokyo"
	if _, err := svc.Update(context.Background(), u.ID, u.Version, set); err != nil {
		t.Fatal(err)
	}
	h.llm.script(call{name: "reply", args: `{"spoken":"Noon."}`})
	ev.ID = "e2"
	h.runNext(t, ev)
	if sys := h.llm.requests[1][0].Content; !strings.Contains(sys, "tz=Asia/Tokyo") {
		t.Fatalf("second turn did not pick up the new zone:\n%s", sys)
	}
}

func TestDisabledUserIsNotAnswered(t *testing.T) {
	svc, u := usersFixture(t)
	if err := svc.SetStatus(context.Background(), u.ID, store.StatusDisabled); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	h.rt.WithUsers(users.NewDirectory(svc.DB))
	ev := chatEvent("e1", "hello", "")
	ev.Actor.Person = u.ID
	h.runNext(t, ev)
	if len(h.llm.requests) != 0 || len(h.chat.sent) != 0 {
		t.Fatalf("disabled user got a turn: %d model calls, sent %q", len(h.llm.requests), h.chat.sent)
	}
}
