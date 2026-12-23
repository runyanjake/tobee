package linking

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
)

func init() { users.Iterations = 1000 }

func newConfirmer(t *testing.T) (*Confirmer, store.User) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "tobee.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := &users.Service{DB: db}
	u, err := svc.Create(context.Background(), users.NewUser{Email: "jake@example.com", FirstName: "Jake"})
	if err != nil {
		t.Fatal(err)
	}
	return &Confirmer{Users: svc}, u
}

func TestLinkerReplies(t *testing.T) {
	c, u := newConfirmer(t)
	ctx := context.Background()
	link := c.For("discord")

	if _, ok := link(ctx, "1", "remind me at noon", true); ok {
		t.Fatal("ordinary message handled")
	}
	if r, ok := link(ctx, "1", "TOBEE-AAAA-AAAA", true); !ok || r != replyBadCode {
		t.Fatalf("unknown code: %q, %v", r, ok)
	}

	code, _, _ := c.Users.StartLink(ctx, u.ID)
	if r, ok := link(ctx, "1", "tobee "+code, false); !ok || r != replyRevoked {
		t.Fatalf("code in a shared channel: %q, %v", r, ok)
	}
	if r, _ := link(ctx, "1", code, true); r != replyBadCode {
		t.Fatalf("revoked code accepted: %q", r)
	}

	code, _, _ = c.Users.StartLink(ctx, u.ID)
	if r, _ := link(ctx, "1", code, true); r != replyLinked {
		t.Fatalf("valid code: %q", r)
	}
	code, _, _ = c.Users.StartLink(ctx, u.ID)
	if r, _ := link(ctx, "1", code, true); r != replyTaken {
		t.Fatalf("already linked account: %q", r)
	}
	if id, err := c.Users.DB.Admin().Resolve(ctx, "discord", "1"); err != nil || id != u.ID {
		t.Fatalf("Resolve() = %q, %v", id, err)
	}
}
