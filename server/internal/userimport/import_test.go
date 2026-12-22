package userimport

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runyanjake/tobee/internal/sandboxfs"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
	"github.com/runyanjake/tobee/server/internal/identity"
)

func newService(t *testing.T) *users.Service {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "tobee.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mem, err := sandboxfs.NewFS(filepath.Join(dir, "memory"), 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	return &users.Service{DB: db, Memory: mem, DefaultTimezone: "UTC"}
}

func TestImportCarriesMemoryAndSessionOnce(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	sessions := t.TempDir()
	s.Memory.Write("users/jake/INDEX.md", "jake's index")
	s.Memory.Write("users/email/jake_example_com/mail.md", "from email")
	os.WriteFile(filepath.Join(sessions, "jake.json"),
		[]byte(`{"person":"jake","transcript":"users/jake/.tobee/conversations/a.md","exchanges":[]}`), 0o644)

	people, err := identity.Load([]string{"IDENTITY_JAKE=discord:123,email:jake@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if err := Import(ctx, s, people, sessions); err != nil {
		t.Fatal(err)
	}
	id, err := s.DB.Admin().Resolve(ctx, "email", "jake@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Memory.Read("users/" + id + "/INDEX.md"); got != "jake's index" {
		t.Fatalf("memory not moved: %q", got)
	}
	if got, _ := s.Memory.Read("users/" + id + "/mail.md"); got != "from email" {
		t.Fatalf("account folder not merged: %q", got)
	}
	b, err := os.ReadFile(filepath.Join(sessions, id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"person":"`+id+`"`) || !strings.Contains(string(b), "users/"+id+"/.tobee/conversations/a.md") {
		t.Fatalf("session not rekeyed: %s", b)
	}
	// Booting again with the same env changes nothing.
	if err := Import(ctx, s, people, sessions); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.DB.Admin().Users(ctx); len(list) != 1 {
		t.Fatalf("%d users after a second import", len(list))
	}
}
