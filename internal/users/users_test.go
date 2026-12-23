package users

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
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

func create(t *testing.T, s *Service, email string) store.User {
	t.Helper()
	u, err := s.Create(context.Background(), NewUser{Email: email, FirstName: "Jake", Password: "correct horse"})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestCreateProvisionsDefaultsAndMemory(t *testing.T) {
	s := newService(t)
	u := create(t, s, " Jake@Example.com ")
	if u.Email != "jake@example.com" || u.Name() != "Jake" || u.Status != store.StatusActive ||
		u.Timezone != "America/Los_Angeles" || u.Locale != "en-US" || u.Version != 1 {
		t.Fatalf("defaults: %+v", u)
	}
	if !s.Memory.DirExists("users/" + u.ID) {
		t.Fatal("memory folder not provisioned")
	}
	for _, n := range []NewUser{
		{Email: "jake", FirstName: "Jake"},
		{Email: "Jake <j@example.com>", FirstName: "Jake"},
		{Email: "j@localhost", FirstName: "Jake"},
		{Email: "j2@example.com"},
		{Email: "j3@example.com", FirstName: "Jake", LastName: strings.Repeat("x", 65)},
	} {
		if _, err := s.Create(context.Background(), n); err == nil {
			t.Errorf("accepted %+v", n)
		}
	}
}

func TestSignUpNeedsAGoodPasswordAndAFreeEmail(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	jake := NewUser{Email: "jake@example.com", FirstName: "Jake", LastName: "Runyan"}
	if _, err := s.SignUp(ctx, jake); err == nil {
		t.Fatal("sign-up without a password")
	}
	jake.Password = "short"
	if _, err := s.SignUp(ctx, jake); err == nil {
		t.Fatal("short password accepted")
	}
	if list, _ := s.DB.Admin().Users(ctx); len(list) != 0 {
		t.Fatal("a refused sign-up left a user behind")
	}
	jake.Password = "correct horse"
	u, err := s.SignUp(ctx, jake)
	if err != nil || u.FirstName != "Jake" || u.LastName != "Runyan" {
		t.Fatalf("SignUp() = %+v, %v", u, err)
	}
	jake.Email = "JAKE@example.com"
	if _, err := s.SignUp(ctx, jake); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("taken email: err = %v", err)
	}
}

func TestUsersOnlyTouchTheirOwnRows(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	a, b := create(t, s, "a@example.com"), create(t, s, "b@example.com")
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
	u := create(t, s, "jake@example.com")
	for _, mut := range []func(*store.Settings){
		func(x *store.Settings) { x.Timezone = "Mars/Olympus" },
		func(x *store.Settings) { x.Locale = "not a locale" },
		func(x *store.Settings) { x.Locale = "xx-YY" },
		func(x *store.Settings) { x.FirstName = "  " },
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
	u := create(t, s, "jake@example.com")
	if got, err := s.Authenticate(ctx, " JAKE@example.com", "correct horse"); err != nil || got.ID != u.ID {
		t.Fatalf("Authenticate() = %+v, %v", got, err)
	}
	if _, err := s.Authenticate(ctx, "jake@example.com", "wrong"); err == nil {
		t.Fatal("wrong password accepted")
	}
	if !s.VerifyPassword(ctx, "jake@example.com", "correct horse") || s.VerifyPassword(ctx, "jake@example.com", "nope") {
		t.Fatal("VerifyPassword disagrees with Authenticate")
	}
	if err := s.SetStatus(ctx, u.ID, store.StatusDisabled); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, "jake@example.com", "correct horse"); err == nil {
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
	u := create(t, s, "jake@example.com")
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
	u := create(t, s, "jake@example.com")
	s.Link(ctx, u.ID, "discord", "123")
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

func TestSetEmailMovesTheSignIn(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	u := create(t, s, "jake@example.com")
	if err := s.SetEmail(ctx, u.ID, "not an email"); err == nil {
		t.Fatal("bad email accepted")
	}
	if err := s.SetEmail(ctx, u.ID, "Jake@New.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, "jake@example.com", "correct horse"); err == nil {
		t.Fatal("old email still signs in")
	}
	if got, err := s.Authenticate(ctx, "jake@new.example", "correct horse"); err != nil || got.ID != u.ID {
		t.Fatalf("Authenticate() = %+v, %v", got, err)
	}
}

func TestFindLinkCode(t *testing.T) {
	for in, want := range map[string]string{
		"tobee-ab2c-k9zz": "TOBEE-AB2C-K9ZZ",
		"Subject: link\n\nmy code is TOBEE-AB2C-K9ZZ thanks": "TOBEE-AB2C-K9ZZ",
	} {
		if got, ok := FindLinkCode(in); !ok || got != want {
			t.Errorf("FindLinkCode(%q) = %q, %v", in, got, ok)
		}
	}
	for _, in := range []string{"hi tobee", "tobee-abc-defg", "xtobee-abcd-efgh", "tobee-abcd-efghi"} {
		if got, ok := FindLinkCode(in); ok {
			t.Errorf("FindLinkCode(%q) = %q", in, got)
		}
	}
}

func TestSelfLinkWithACode(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	u := create(t, s, "jake@example.com")
	s.Memory.Write("users/discord/123/notes.md", "old notes")
	code, exp, err := s.StartLink(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if found, ok := FindLinkCode("here: " + strings.ToLower(code)); !ok || found != code {
		t.Fatalf("issued code %q not recognised (%q)", code, found)
	}
	if got, ok := s.PendingLink(ctx, u.ID); !ok || got.Unix() != exp.Unix() {
		t.Fatalf("PendingLink = %v, %v", got, ok)
	}
	if _, err := s.ConfirmLink(ctx, "discord", "123", "TOBEE-AAAA-AAAA"); !errors.Is(err, ErrLinkCode) {
		t.Fatalf("wrong code: err = %v", err)
	}
	if _, err := s.ConfirmLink(ctx, "discord", "123", strings.ToLower(code)); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Memory.Read("users/" + u.ID + "/notes.md"); got != "old notes" {
		t.Fatalf("account folder not merged: %q", got)
	}
	if _, ok := s.PendingLink(ctx, u.ID); ok {
		t.Fatal("code still pending after use")
	}
	if _, err := s.ConfirmLink(ctx, "email", "j@example.com", code); !errors.Is(err, ErrLinkCode) {
		t.Fatalf("reused code: err = %v", err)
	}
	if id := NewDirectory(s.DB).Person("discord", "123"); id != u.ID {
		t.Fatalf("Person() = %q", id)
	}
}

func TestRevokedCodeStopsWorking(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	u := create(t, s, "jake@example.com")
	code, _, _ := s.StartLink(ctx, u.ID)
	if err := s.RevokeLinkCode(ctx, code); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmLink(ctx, "discord", "1", code); !errors.Is(err, ErrLinkCode) {
		t.Fatalf("revoked code: err = %v", err)
	}
}

func TestCreateSeedsOneRowPerFeature(t *testing.T) {
	s := newService(t)
	u := create(t, s, "jake@example.com")
	if len(u.Features) != len(Features) {
		t.Fatalf("Features = %v, want one per registry entry", u.Features)
	}
	for _, f := range Features {
		if on, ok := u.Features[f.Key]; !ok || on != f.Default {
			t.Errorf("%s = %v (present %v), want %v", f.Key, on, ok, f.Default)
		}
	}
	if !u.Features["discord"] || u.Features["email"] {
		t.Fatalf("defaults: %v", u.Features)
	}
}

func TestEnabledFallsBackToTheRegistry(t *testing.T) {
	for _, tc := range []struct {
		features map[string]bool
		key      string
		want     bool
	}{
		{nil, "discord", true},
		{nil, "email", false},
		{map[string]bool{"discord": false}, "discord", false},
		{map[string]bool{"email": true}, "email", true},
		{map[string]bool{"slack": true}, "slack", false},
		{nil, "slack", false},
	} {
		if got := Enabled(store.User{Features: tc.features}, tc.key); got != tc.want {
			t.Errorf("Enabled(%v, %q) = %v, want %v", tc.features, tc.key, got, tc.want)
		}
	}
	if _, ok := FeatureByKey("slack"); ok {
		t.Fatal("unknown key found")
	}
	if f, ok := FeatureByKey("email"); !ok || f.Available {
		t.Fatalf("email = %+v, %v", f, ok)
	}
}

func TestSetFeatureValidatesAndRefreshesTheDirectory(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	u := create(t, s, "jake@example.com")
	d := NewDirectory(s.DB)
	d.Current(ctx, u.ID)

	if err := s.SetFeature(ctx, u.ID, "slack", true); err == nil || err.Error() != `unknown feature "slack"` {
		t.Fatalf("unknown: err = %v", err)
	}
	if err := s.SetFeature(ctx, u.ID, "email", true); err == nil || err.Error() != "email isn't available yet" {
		t.Fatalf("unavailable: err = %v", err)
	}
	if err := s.SetFeature(ctx, u.ID, "email", false); err != nil {
		t.Fatalf("turning an unavailable feature off: %v", err)
	}
	if err := s.SetFeature(ctx, u.ID, "discord", false); err != nil {
		t.Fatal(err)
	}
	got, _ := d.Current(ctx, u.ID)
	if Enabled(got, "discord") || got.Version != u.Version+2 {
		t.Fatalf("not refreshed: %+v", got)
	}
}

func TestDiscordChannelValidation(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	u := create(t, s, "jake@example.com")
	d := NewDirectory(s.DB)
	d.Current(ctx, u.ID)

	for _, tc := range []struct{ id, label, want string }{
		{"123", "", "that doesn't look like a Discord channel ID"},
		{"12345678901234567a", "", "that doesn't look like a Discord channel ID"},
		{"123456789012345678901", "", "that doesn't look like a Discord channel ID"},
		{"123456789012345678", strings.Repeat("x", 65), "label must be at most 64 characters"},
	} {
		if _, err := s.AddDiscordChannel(ctx, u.ID, tc.id, tc.label); err == nil || err.Error() != tc.want {
			t.Errorf("Add(%q, %d-char label): err = %v, want %q", tc.id, len(tc.label), err, tc.want)
		}
	}

	c, err := s.AddDiscordChannel(ctx, u.ID, " 123456789012345678 ", " "+strings.Repeat("é", 64)+" ")
	if err != nil {
		t.Fatal(err)
	}
	if c.ChannelID != "123456789012345678" || c.Label != strings.Repeat("é", 64) {
		t.Fatalf("not trimmed: %+v", c)
	}
	if _, err := s.AddDiscordChannel(ctx, u.ID, "123456789012345678", ""); err == nil || err.Error() != "that channel is already added" {
		t.Fatalf("duplicate: err = %v", err)
	}
	got, _ := d.Current(ctx, u.ID)
	if len(got.DiscordChannels) != 1 || got.DiscordChannels[0] != c.ChannelID {
		t.Fatalf("Directory not refreshed after add: %+v", got)
	}

	for i := 1; i < 25; i++ {
		if _, err := s.AddDiscordChannel(ctx, u.ID, fmt.Sprintf("1%017d", i), ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddDiscordChannel(ctx, u.ID, "99999999999999999", ""); err == nil || err.Error() != "you can add up to 25 channels" {
		t.Fatalf("cap: err = %v", err)
	}

	other := create(t, s, "ana@example.com")
	if err := s.RemoveDiscordChannel(ctx, other.ID, c.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("removed another user's channel: err = %v", err)
	}
	if err := s.RemoveDiscordChannel(ctx, u.ID, c.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = d.Current(ctx, u.ID)
	if len(got.DiscordChannels) != 24 || got.DiscordChannels[0] == c.ChannelID {
		t.Fatalf("Directory not refreshed after remove: %v", got.DiscordChannels)
	}
}

func TestLocalesAreWellFormedAndUnique(t *testing.T) {
	seen := map[string]bool{}
	for i, l := range Locales {
		if !localeRe.MatchString(l.Tag) || l.Name == "" {
			t.Errorf("bad locale %+v", l)
		}
		if seen[l.Tag] {
			t.Errorf("duplicate locale %q", l.Tag)
		}
		seen[l.Tag] = true
		if i > 0 && Locales[i-1].Name >= l.Name {
			t.Errorf("not sorted by name at %q", l.Name)
		}
	}
	if !seen["en-US"] {
		t.Error("en-US missing")
	}
}

func TestLocaleMustBeListedUnlessUnchanged(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	u := create(t, s, "jake@example.com")
	set := u.Settings
	set.Locale = "xx-YY"
	if _, err := s.Update(ctx, u.ID, u.Version, set); err == nil || err.Error() != "pick a locale from the list" {
		t.Fatalf("unlisted locale: err = %v", err)
	}
	set.Locale = "ja-JP"
	u, err := s.Update(ctx, u.ID, u.Version, set)
	if err != nil || u.Locale != "ja-JP" {
		t.Fatalf("listed locale: %+v, %v", u, err)
	}

	set.Locale = "en-ZZ"
	if u, err = s.DB.For(u.ID).UpdateSettings(ctx, u.Version, set); err != nil {
		t.Fatal(err)
	}
	set.FirstName = "Jacob"
	if u, err = s.Update(ctx, u.ID, u.Version, set); err != nil || u.FirstName != "Jacob" || u.Locale != "en-ZZ" {
		t.Fatalf("unchanged unlisted locale: %+v, %v", u, err)
	}
	set.Locale = "xx-YY"
	if _, err := s.Update(ctx, u.ID, u.Version, set); err == nil {
		t.Fatal("changed to another unlisted locale")
	}
}
