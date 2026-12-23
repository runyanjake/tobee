package users

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/runyanjake/tobee/internal/sandboxfs"
	"github.com/runyanjake/tobee/internal/store"
)

func init() { Iterations = 1000 }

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

func create(t *testing.T, s *Service, login string) store.User {
	t.Helper()
	u, err := s.Create(context.Background(), NewUser{Login: login, Password: "correct horse"})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestCreateProvisionsDefaultsAndMemory(t *testing.T) {
	s := newService(t)
	u := create(t, s, "Jake")
	if u.Login != "jake" || u.DisplayName != "jake" || u.Status != store.StatusActive ||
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

func TestSignUpNeedsAGoodPasswordAndAFreeLogin(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	if _, err := s.SignUp(ctx, NewUser{Login: "jake"}); err == nil {
		t.Fatal("sign-up without a password")
	}
	if _, err := s.SignUp(ctx, NewUser{Login: "jake", Password: "short"}); err == nil {
		t.Fatal("short password accepted")
	}
	if list, _ := s.DB.Admin().Users(ctx); len(list) != 0 {
		t.Fatal("a refused sign-up left a user behind")
	}
	if _, err := s.SignUp(ctx, NewUser{Login: "jake", Password: "correct horse"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SignUp(ctx, NewUser{Login: "Jake", Password: "correct horse"}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("taken login: err = %v", err)
	}
}

func TestUsersOnlyTouchTheirOwnRows(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	a, b := create(t, s, "a"), create(t, s, "b")
	inB, err := s.Link(ctx, b.ID, "discord", "2")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Unlink(ctx, a.ID, inB.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a unlinked b's account: err = %v", err)
	}
	set := a.Settings
	set.Timezone = "Europe/London"
	if _, err := s.Update(ctx, a.ID, a.Version, set); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.DB.For(b.ID).Get(ctx); got.Timezone != "America/Los_Angeles" || got.Version != 1 {
		t.Fatalf("b changed by a's update: %+v", got)
	}
	if _, err := s.Update(ctx, a.ID, a.Version, set); !errors.Is(err, store.ErrStale) {
		t.Fatalf("stale version: err = %v", err)
	}
}

func TestBadSettingsAreRefused(t *testing.T) {
	s := newService(t)
	u := create(t, s, "jake")
	for _, mut := range []func(*store.Settings){
		func(x *store.Settings) { x.Timezone = "Mars/Olympus" },
		func(x *store.Settings) { x.Locale = "not a locale" },
		func(x *store.Settings) { x.DisplayName = "  " },
		func(x *store.Settings) { x.TurnsPerHour = 0 },
		func(x *store.Settings) { x.TurnsPerHour = MaxTurnsPerHour + 1 },
	} {
		set := u.Settings
		mut(&set)
		if _, err := s.Update(context.Background(), u.ID, u.Version, set); err == nil {
			t.Errorf("accepted %+v", set)
		}
	}
}

func TestAuthenticateAndDisable(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	u := create(t, s, "jake")
	if got, err := s.Authenticate(ctx, "JAKE", "correct horse"); err != nil || got.ID != u.ID {
		t.Fatalf("Authenticate() = %+v, %v", got, err)
	}
	if _, err := s.Authenticate(ctx, "jake", "wrong"); err == nil {
		t.Fatal("wrong password accepted")
	}
	if !s.VerifyPassword(ctx, "jake", "correct horse") || s.VerifyPassword(ctx, "jake", "nope") {
		t.Fatal("VerifyPassword disagrees with Authenticate")
	}
	if err := s.SetStatus(ctx, u.ID, store.StatusDisabled); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, "jake", "correct horse"); err == nil {
		t.Fatal("disabled user signed in")
	}
	if err := s.SetStatus(ctx, u.ID, "banned"); err == nil {
		t.Fatal("unknown status accepted")
	}
	if CheckPassword("", "") || CheckPassword("pbkdf2-sha256$x$y$z", "z") {
		t.Fatal("malformed hash matched")
	}
	if err := s.Delete(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if !s.Memory.DirExists("users/" + u.ID) {
		t.Fatal("deleting a user deleted their memory")
	}
}

func TestLinkMergesTheAccountsOldFolder(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	u := create(t, s, "jake")
	s.Memory.Write("users/discord/123/notes.md", "old notes")
	s.Memory.Write("users/discord/123/INDEX.md", "old index")
	s.Memory.Write("users/"+u.ID+"/INDEX.md", "new index")
	if _, err := s.Link(ctx, u.ID, "discord", "123"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Memory.Read("users/" + u.ID + "/notes.md"); got != "old notes" {
		t.Fatalf("notes not merged: %q", got)
	}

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
	u := create(t, s, "jake")
	s.Link(ctx, u.ID, "discord", "123")
	d := NewDirectory(s.DB)

	if p, err := d.Resolve(ctx, "Discord", "123"); p != u.ID || err != nil {
		t.Fatalf("Resolve() = %q, %v; want %q", p, err, u.ID)
	}
	if p, err := d.Resolve(ctx, "discord", " 999 "); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unlinked Resolve() = %q, %v", p, err)
	}
	if _, ok := d.Current(ctx, "discord:999"); ok {
		t.Fatal("unlinked account treated as a user")
	}

	got, ok := d.Current(ctx, u.ID)
	if !ok || got.Timezone != "America/Los_Angeles" {
		t.Fatalf("Current() = %+v, %v", got, ok)
	}

	set := got.Settings
	set.Timezone = "Asia/Tokyo"
	if _, err := s.Update(ctx, u.ID, got.Version, set); err != nil {
		t.Fatal(err)
	}
	got, _ = d.Current(ctx, u.ID)
	if got.Timezone != "Asia/Tokyo" || got.Version != 2 {
		t.Fatalf("not refreshed: %+v", got)
	}
	if loc := Location(got, time.UTC); loc.String() != "Asia/Tokyo" {
		t.Fatalf("Location() = %v", loc)
	}

	if err := s.Delete(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.Current(ctx, u.ID); ok {
		t.Fatal("deleted user still current")
	}
}

func TestUnlinkedListsAccountFoldersNoUserLinked(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	u := create(t, s, "jake")
	for _, f := range []string{
		"users/discord/123/INDEX.md",
		"users/discord/123/facts/cat.md",
		"users/email/me_example_com/INDEX.md",
		"users/discord/456/INDEX.md",
		"users/" + u.ID + "/notes.md",
		"shared/INDEX.md",
	} {
		if err := s.Memory.Write(f, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.Admin().Link(ctx, u.ID, "discord", "456"); err != nil {
		t.Fatal(err)
	}

	got, err := s.Unlinked(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []Unlinked{{"users/discord/123", 2}, {"users/email/me_example_com", 1}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("Unlinked() = %+v, want %+v", got, want)
	}
}
