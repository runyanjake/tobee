package users

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runyanjake/tobee/internal/identity"
	"github.com/runyanjake/tobee/internal/sandboxfs"
	"github.com/runyanjake/tobee/internal/store"
)

func init() { Iterations = 1000 } // the real work factor makes tests slow

func newService(t *testing.T) *Service {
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
	return &Service{DB: db, Memory: mem, DefaultTimezone: "America/Los_Angeles"}
}

func create(t *testing.T, s *Service, login, role string) store.User {
	t.Helper()
	u, err := s.Create(context.Background(), NewUser{Login: login, Role: role, Password: "correct horse"})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestCreateProvisionsDefaultsAndMemory(t *testing.T) {
	s := newService(t)
	u := create(t, s, "Jake", "")
	if u.Login != "jake" || u.DisplayName != "jake" || u.Role != store.RoleMember ||
		u.Timezone != "America/Los_Angeles" || u.Locale != "en-US" || u.Version != 1 {
		t.Fatalf("defaults: %+v", u)
	}
	if !s.Memory.DirExists("users/" + u.ID) {
		t.Fatal("memory folder not provisioned")
	}
	if _, err := s.Create(context.Background(), NewUser{Login: "../x"}); err == nil {
		t.Fatal("bad login accepted")
	}
}

func TestMembersChangeOnlyTheirOwnBasics(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	owner := create(t, s, "owner", store.RoleOwner)
	m := create(t, s, "member", "")
	other := create(t, s, "other", "")

	set := m.Settings
	set.Timezone, set.Role, set.Status = "Europe/London", store.RoleOwner, store.StatusDisabled
	got, err := s.Update(ctx, m, m.ID, m.Version, set)
	if err != nil {
		t.Fatal(err)
	}
	if got.Timezone != "Europe/London" || got.Role != store.RoleMember || got.Status != store.StatusActive {
		t.Fatalf("member promoted themselves: %+v", got)
	}
	if _, err := s.Update(ctx, m, other.ID, other.Version, other.Settings); !errors.Is(err, ErrForbidden) {
		t.Fatalf("member edited someone else: %v", err)
	}
	for name, call := range map[string]func() error{
		"link":     func() error { _, err := s.Link(ctx, m, m.ID, "discord", "1"); return err },
		"delete":   func() error { return s.Delete(ctx, m, other.ID) },
		"password": func() error { return s.SetPassword(ctx, m, other.ID, "long enough") },
	} {
		if err := call(); !errors.Is(err, ErrForbidden) {
			t.Errorf("member %s: err = %v, want ErrForbidden", name, err)
		}
	}
	// The owner can.
	set = other.Settings
	set.Status = store.StatusDisabled
	if got, err := s.Update(ctx, owner, other.ID, other.Version, set); err != nil || got.Status != store.StatusDisabled {
		t.Fatalf("owner disable: %+v, %v", got, err)
	}
	if _, err := s.Update(ctx, owner, m.ID, m.Version, m.Settings); !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale version: err = %v", err)
	}
}

func TestTheLastOwnerStays(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	owner := create(t, s, "owner", store.RoleOwner)
	set := owner.Settings
	set.Role = store.RoleMember
	if _, err := s.Update(ctx, owner, owner.ID, owner.Version, set); err == nil {
		t.Fatal("last owner demoted")
	}
	if err := s.Delete(ctx, owner, owner.ID); err == nil {
		t.Fatal("owner deleted themselves")
	}
	if err := s.Delete(ctx, Operator, owner.ID); err == nil {
		t.Fatal("last owner deleted")
	}
	second := create(t, s, "second", store.RoleOwner)
	if err := s.Delete(ctx, second, owner.ID); err != nil {
		t.Fatalf("with another owner: %v", err)
	}
	if !s.Memory.DirExists("users/" + owner.ID) {
		t.Fatal("deleting a user deleted their memory")
	}
}

func TestBadSettingsAreRefused(t *testing.T) {
	s := newService(t)
	u := create(t, s, "jake", store.RoleOwner)
	for _, mut := range []func(*store.Settings){
		func(x *store.Settings) { x.Timezone = "Mars/Olympus" },
		func(x *store.Settings) { x.Locale = "not a locale" },
		func(x *store.Settings) { x.DisplayName = "  " },
		func(x *store.Settings) { x.Role = "admin" },
	} {
		set := u.Settings
		mut(&set)
		if _, err := s.Update(context.Background(), u, u.ID, u.Version, set); err == nil {
			t.Errorf("accepted %+v", set)
		}
	}
}

func TestAuthenticate(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	owner := create(t, s, "owner", store.RoleOwner)
	u := create(t, s, "jake", "")
	if got, err := s.Authenticate(ctx, "JAKE", "correct horse"); err != nil || got.ID != u.ID {
		t.Fatalf("Authenticate() = %+v, %v", got, err)
	}
	if _, err := s.Authenticate(ctx, "jake", "wrong"); err == nil {
		t.Fatal("wrong password accepted")
	}
	set := u.Settings
	set.Status = store.StatusDisabled
	s.Update(ctx, owner, u.ID, u.Version, set)
	if _, err := s.Authenticate(ctx, "jake", "correct horse"); err == nil {
		t.Fatal("disabled user signed in")
	}
	if CheckPassword("", "") || CheckPassword("pbkdf2-sha256$x$y$z", "z") {
		t.Fatal("malformed hash matched")
	}
	if _, err := HashPassword("short"); err == nil {
		t.Fatal("short password accepted")
	}
}

func TestLinkMergesTheAccountsOldFolder(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	owner := create(t, s, "owner", store.RoleOwner)
	u := create(t, s, "jake", "")
	s.Memory.Write("users/discord/123/notes.md", "old notes")
	s.Memory.Write("users/discord/123/INDEX.md", "old index")
	s.Memory.Write("users/"+u.ID+"/INDEX.md", "new index")
	if _, err := s.Link(ctx, owner, u.ID, "discord", "123"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Memory.Read("users/" + u.ID + "/notes.md"); got != "old notes" {
		t.Fatalf("notes not merged: %q", got)
	}
	// A clash is left where it was, never overwritten.
	if got, _ := s.Memory.Read("users/" + u.ID + "/INDEX.md"); got != "new index" {
		t.Fatalf("index overwritten: %q", got)
	}
	if got, _ := s.Memory.Read("users/discord/123/INDEX.md"); got != "old index" {
		t.Fatalf("clashing file lost: %q", got)
	}
}

func TestDirectoryRefreshesOnlyWhenTheVersionMoves(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	owner := create(t, s, "owner", store.RoleOwner)
	u := create(t, s, "jake", "")
	s.Link(ctx, owner, u.ID, "discord", "123")
	d := NewDirectory(s.DB)

	if p := d.Person("Discord", "123"); p != u.ID {
		t.Fatalf("Person() = %q, want %q", p, u.ID)
	}
	if p := d.Person("discord", " 999 "); p != "discord:999" {
		t.Fatalf("unlinked Person() = %q", p)
	}
	if p := d.Person("discord", ""); p != "" {
		t.Fatalf("no account: %q", p)
	}
	if _, ok := d.Current(ctx, "discord:999"); ok {
		t.Fatal("unlinked account treated as a user")
	}

	got, ok := d.Current(ctx, u.ID)
	if !ok || got.Timezone != "America/Los_Angeles" {
		t.Fatalf("Current() = %+v, %v", got, ok)
	}
	// An edit made elsewhere (the web app) shows up on the next input.
	set := got.Settings
	set.Timezone = "Asia/Tokyo"
	if _, err := s.Update(ctx, u, u.ID, got.Version, set); err != nil {
		t.Fatal(err)
	}
	got, _ = d.Current(ctx, u.ID)
	if got.Timezone != "Asia/Tokyo" || got.Version != 2 {
		t.Fatalf("not refreshed: %+v", got)
	}
	if loc := Location(got, time.UTC); loc.String() != "Asia/Tokyo" {
		t.Fatalf("Location() = %v", loc)
	}
	// A deleted user stops being a user.
	if err := s.Delete(ctx, owner, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.Current(ctx, u.ID); ok {
		t.Fatal("deleted user still current")
	}
}

func TestImportIdentitiesCarriesMemoryAndSessionOnce(t *testing.T) {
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
	if err := s.ImportIdentities(ctx, people, sessions); err != nil {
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
	if err := s.ImportIdentities(ctx, people, sessions); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.DB.Admin().Users(ctx); len(list) != 1 {
		t.Fatalf("%d users after a second import", len(list))
	}
}
