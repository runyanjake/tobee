package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func open(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "tobee.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func settings(name string) Settings {
	return Settings{FirstName: name, Timezone: "UTC", Locale: "en-US"}
}

func mustCreate(t *testing.T, db *DB, email string) User {
	t.Helper()
	u, err := db.Admin().CreateUser(context.Background(), email, settings(email), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestOpenTwiceKeepsData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tobee.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := db.Admin().CreateUser(context.Background(), "Jake@Example.com", settings("Jake"), nil, nil)
	db.Close()
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got, err := db.Admin().User(context.Background(), u.ID); err != nil || got.Email != "jake@example.com" {
		t.Fatalf("User() = %+v, %v", got, err)
	}
}

func TestCreateUserRollsBackWhenProvisioningFails(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	var gotID string
	_, err := db.Admin().CreateUser(ctx, "jake", settings("Jake"), nil, func(id string) error {
		gotID = id
		return errors.New("disk full")
	})
	if err == nil {
		t.Fatal("create succeeded")
	}
	if _, err := db.Admin().User(ctx, gotID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("row kept after failed provisioning: %v", err)
	}
	if len(gotID) != len("u-")+36 || gotID[:2] != "u-" {
		t.Fatalf("id %q is not u-<uuid>", gotID)
	}
}

func TestEmailIsUnique(t *testing.T) {
	db := open(t)
	mustCreate(t, db, "jake@example.com")
	if _, err := db.Admin().CreateUser(context.Background(), " JAKE@example.com", settings("Other"), nil, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
}

func TestUpdateSettingsBumpsVersionAndRefusesStaleWrites(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	u := mustCreate(t, db, "jake")
	h := db.For(u.ID)

	set := u.Settings
	set.Timezone = "America/New_York"
	got, err := h.UpdateSettings(ctx, u.Version, set)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != u.Version+1 || got.Timezone != "America/New_York" || got.Status != StatusActive {
		t.Fatalf("after update: %+v", got)
	}
	if v, _ := h.Version(ctx); v != got.Version {
		t.Fatalf("Version() = %d, want %d", v, got.Version)
	}

	if _, err := h.UpdateSettings(ctx, u.Version, settings("Stale")); !errors.Is(err, ErrStale) {
		t.Fatalf("stale write: err = %v, want ErrStale", err)
	}
	if _, err := db.For("u-missing").UpdateSettings(ctx, 1, settings("x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing user: err = %v, want ErrNotFound", err)
	}
}

func TestLinkResolveAndScopedIntegrations(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	a, b := mustCreate(t, db, "a"), mustCreate(t, db, "b")
	admin := db.Admin()
	if _, err := admin.Link(ctx, a.ID, "Discord", " 123 "); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Link(ctx, b.ID, "discord", "123"); !errors.Is(err, ErrConflict) {
		t.Fatalf("second link of one account: err = %v, want ErrConflict", err)
	}
	inB, err := admin.Link(ctx, b.ID, "email", "B@Example.com")
	if err != nil {
		t.Fatal(err)
	}
	if id, err := admin.Resolve(ctx, "DISCORD", "123"); err != nil || id != a.ID {
		t.Fatalf("Resolve() = %q, %v; want %q", id, err, a.ID)
	}
	if _, err := admin.Resolve(ctx, "discord", "999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unlinked: err = %v", err)
	}

	links, _ := db.For(a.ID).Integrations(ctx)
	if len(links) != 1 || links[0].AccountID != "123" {
		t.Fatalf("a's integrations = %+v", links)
	}
	if err := admin.Unlink(ctx, a.ID, inB.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unlinking b's account as a: err = %v", err)
	}
}

func TestDeleteUserRemovesLinksAndLogins(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	u := mustCreate(t, db, "jake")
	admin := db.Admin()
	admin.Link(ctx, u.ID, "discord", "1")
	admin.CreateWebSession(ctx, "tok", WebSession{UserID: u.ID, CSRF: "c", Expires: time.Now().Add(time.Hour)})
	if err := admin.DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Resolve(ctx, "discord", "1"); !errors.Is(err, ErrNotFound) {
		t.Fatal("link outlived its user")
	}
	if _, err := admin.WebSession(ctx, "tok"); !errors.Is(err, ErrNotFound) {
		t.Fatal("login outlived its user")
	}
	if err := admin.DeleteUser(ctx, u.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: err = %v", err)
	}
}

func TestWebSessionsExpireAndPasswordChangeSignsOut(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	u := mustCreate(t, db, "jake")
	admin := db.Admin()
	admin.CreateWebSession(ctx, "old", WebSession{UserID: u.ID, CSRF: "c", Expires: time.Now().Add(-time.Minute)})
	admin.CreateWebSession(ctx, "live", WebSession{UserID: u.ID, CSRF: "c", Expires: time.Now().Add(time.Hour)})
	if _, err := admin.WebSession(ctx, "old"); !errors.Is(err, ErrNotFound) {
		t.Fatal("expired session accepted")
	}
	if s, err := admin.WebSession(ctx, "live"); err != nil || s.UserID != u.ID {
		t.Fatalf("live session: %+v, %v", s, err)
	}
	if err := db.For(u.ID).SetPasswordHash(ctx, "h"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.WebSession(ctx, "live"); !errors.Is(err, ErrNotFound) {
		t.Fatal("password change left a browser signed in")
	}
	if _, hash, err := admin.Credentials(ctx, "JAKE"); err != nil || hash != "h" {
		t.Fatalf("Credentials() = %q, %v", hash, err)
	}
}

func TestConcurrentOpensMigrateOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tobee.db")
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() {
			db, err := Open(path)
			if err == nil {
				db.Close()
			}
			errs <- err
		}()
	}
	for i := 0; i < 4; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent open: %v", err)
		}
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	db.sql.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n)
	if n != len(migrations) {
		t.Fatalf("%d migration rows, want %d", n, len(migrations))
	}
}

func TestSetStatusBumpsVersionAndSignsOut(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	u := mustCreate(t, db, "jake")
	db.Admin().CreateWebSession(ctx, "tok", WebSession{UserID: u.ID, CSRF: "c", Expires: time.Now().Add(time.Hour)})
	if err := db.For(u.ID).SetStatus(ctx, StatusDisabled); err != nil {
		t.Fatal(err)
	}
	got, _ := db.For(u.ID).Get(ctx)
	if got.Status != StatusDisabled || got.Version != u.Version+1 {
		t.Fatalf("after disable: %+v", got)
	}
	if _, err := db.Admin().WebSession(ctx, "tok"); !errors.Is(err, ErrNotFound) {
		t.Fatal("disabled user still signed in")
	}
}

func TestNamesMigrationKeepsExistingDisplayNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tobee.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`,
		migrations[0],
		`INSERT INTO schema_migrations VALUES (1, 0)`,
		`INSERT INTO users (id, login, display_name, timezone, created_at, updated_at) VALUES ('u-1', 'jake', 'Jake R', 'UTC', 0, 0)`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	u, err := db.Admin().User(context.Background(), "u-1")
	if err != nil || u.FirstName != "Jake R" || u.LastName != "" || u.Email != "jake" {
		t.Fatalf("migrated user = %+v, %v", u, err)
	}
}

func TestNamesAndEmailAreStored(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	u := mustCreate(t, db, "jake@example.com")
	mustCreate(t, db, "taken@example.com")
	set := u.Settings
	set.FirstName, set.LastName = "Jake", "Runyan"
	got, err := db.For(u.ID).UpdateSettings(ctx, u.Version, set)
	if err != nil || got.Name() != "Jake Runyan" {
		t.Fatalf("UpdateSettings() = %+v, %v", got, err)
	}
	var display string
	db.sql.QueryRow(`SELECT display_name FROM users WHERE id = ?`, u.ID).Scan(&display)
	if display != "Jake Runyan" {
		t.Fatalf("display_name = %q; older builds still read it", display)
	}
	if err := db.For(u.ID).SetEmail(ctx, "Taken@example.com"); !errors.Is(err, ErrConflict) {
		t.Fatalf("taken email: err = %v", err)
	}
	if err := db.For(u.ID).SetEmail(ctx, " New@Example.com"); err != nil {
		t.Fatal(err)
	}
	if got, err := db.Admin().UserByEmail(ctx, "new@example.com"); err != nil || got.ID != u.ID {
		t.Fatalf("UserByEmail() = %+v, %v", got, err)
	}
}

func TestConfirmLinkSpendsTheCodeOnlyWhenItLinks(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	a, b := mustCreate(t, db, "a"), mustCreate(t, db, "b")
	admin := db.Admin()
	if _, err := admin.Link(ctx, b.ID, "discord", "taken"); err != nil {
		t.Fatal(err)
	}
	if err := db.For(a.ID).CreateLinkCode(ctx, "h1", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ConfirmLink(ctx, "h1", "discord", "taken"); !errors.Is(err, ErrConflict) {
		t.Fatalf("linked account: err = %v, want ErrConflict", err)
	}
	in, err := admin.ConfirmLink(ctx, "h1", "Discord", " 42 ")
	if err != nil {
		t.Fatal(err)
	}
	if in.UserID != a.ID || in.AccountID != "42" || in.VerifiedAt.IsZero() {
		t.Fatalf("integration = %+v", in)
	}
	if _, err := admin.ConfirmLink(ctx, "h1", "discord", "43"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reused code: err = %v, want ErrNotFound", err)
	}
	links, _ := db.For(a.ID).Integrations(ctx)
	if len(links) != 1 || links[0].VerifiedAt.IsZero() {
		t.Fatalf("a's integrations = %+v", links)
	}
	links, _ = db.For(b.ID).Integrations(ctx)
	if len(links) != 1 || !links[0].VerifiedAt.IsZero() {
		t.Fatalf("backend link should be unverified: %+v", links)
	}
}

func TestLinkCodesExpireAndAreReplaced(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	a := mustCreate(t, db, "a")
	admin, h := db.Admin(), db.For(a.ID)
	mustCreateLinkCode(t, h, "old", -time.Second)
	if _, err := admin.ConfirmLink(ctx, "old", "discord", "1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired code: err = %v", err)
	}
	if _, err := h.PendingLinkCode(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired code still pending: %v", err)
	}
	mustCreateLinkCode(t, h, "first", time.Minute)
	mustCreateLinkCode(t, h, "second", time.Minute)
	if _, err := admin.ConfirmLink(ctx, "first", "discord", "1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replaced code: err = %v", err)
	}
	if _, err := h.PendingLinkCode(ctx); err != nil {
		t.Fatalf("new code not pending: %v", err)
	}

	if err := h.SetStatus(ctx, StatusDisabled); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ConfirmLink(ctx, "second", "discord", "1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabled user's code: err = %v", err)
	}
}

func mustCreateLinkCode(t *testing.T, h *Scoped, codeHash string, ttl time.Duration) {
	t.Helper()
	if err := h.CreateLinkCode(context.Background(), codeHash, time.Now().Add(ttl)); err != nil {
		t.Fatal(err)
	}
}
func countRows(t *testing.T, db *DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.sql.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestFreshDBMigratesToTheLatestVersion(t *testing.T) {
	db := open(t)
	if n := countRows(t, db, `SELECT MAX(version) FROM schema_migrations`); n != len(migrations) || n < 5 {
		t.Fatalf("schema version = %d, want %d", n, len(migrations))
	}
}

func TestFeaturesMigrationSeedsExistingUsers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tobee.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	qs := []string{`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`}
	qs = append(qs, migrations[:4]...)
	qs = append(qs,
		`INSERT INTO schema_migrations VALUES (1, 0), (2, 0), (3, 0), (4, 0)`,
		`INSERT INTO users (id, login, display_name, timezone, created_at, updated_at) VALUES ('u-1', 'jake', 'Jake', 'UTC', 0, 0)`,
	)
	for _, q := range qs {
		if _, err := raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	u, err := db.Admin().User(context.Background(), "u-1")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{"discord": true, "email": false}; !reflect.DeepEqual(u.Features, want) {
		t.Fatalf("Features = %v, want %v", u.Features, want)
	}
	if len(u.DiscordChannels) != 0 {
		t.Fatalf("DiscordChannels = %v", u.DiscordChannels)
	}
}

func TestCreateUserSeedsFeatures(t *testing.T) {
	db := open(t)
	u, err := db.Admin().CreateUser(context.Background(), "jake", settings("Jake"), map[string]bool{"discord": true, "email": false}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{"discord": true, "email": false}; !reflect.DeepEqual(u.Features, want) {
		t.Fatalf("Features = %v, want %v", u.Features, want)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM user_features WHERE user_id = ?`, u.ID); n != 2 {
		t.Fatalf("%d feature rows, want 2", n)
	}
}

func TestSetFeatureUpsertsAndBumpsVersion(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	u := mustCreate(t, db, "jake")
	h := db.For(u.ID)
	for i, on := range []bool{true, false} {
		if err := h.SetFeature(ctx, "discord", on); err != nil {
			t.Fatal(err)
		}
		got, _ := h.Get(ctx)
		if got.Features["discord"] != on || got.Version != u.Version+int64(i)+1 {
			t.Fatalf("after SetFeature(%v): %+v", on, got)
		}
	}
	if err := db.For("u-missing").SetFeature(ctx, "discord", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing user: err = %v", err)
	}
}

func TestDiscordChannelsAreScopedAndBumpVersion(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	jake, ana := mustCreate(t, db, "jake"), mustCreate(t, db, "ana")
	h := db.For(jake.ID)

	a, err := h.AddDiscordChannel(ctx, "111111111111111111", "general")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.AddDiscordChannel(ctx, "222222222222222222", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.AddDiscordChannel(ctx, "111111111111111111", "again"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate: err = %v", err)
	}
	if _, err := db.For(ana.ID).AddDiscordChannel(ctx, "111111111111111111", ""); err != nil {
		t.Fatalf("a channel is unique per user only: %v", err)
	}
	got, _ := h.Get(ctx)
	if want := []string{"111111111111111111", "222222222222222222"}; !reflect.DeepEqual(got.DiscordChannels, want) || got.Version != jake.Version+2 {
		t.Fatalf("after adds: %+v", got)
	}
	list, err := h.DiscordChannels(ctx)
	if err != nil || len(list) != 2 || list[0].ID != a.ID || list[0].Label != "general" {
		t.Fatalf("DiscordChannels() = %+v, %v", list, err)
	}

	if err := db.For(ana.ID).RemoveDiscordChannel(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed another user's channel: err = %v", err)
	}
	if err := h.RemoveDiscordChannel(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveDiscordChannel(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second remove: err = %v", err)
	}
	got, _ = h.Get(ctx)
	if want := []string{"222222222222222222"}; !reflect.DeepEqual(got.DiscordChannels, want) || got.Version != jake.Version+3 {
		t.Fatalf("after remove: %+v", got)
	}
}

func TestDeleteUserCascadesToFeaturesAndChannels(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	u, _ := db.Admin().CreateUser(ctx, "jake", settings("Jake"), map[string]bool{"discord": true}, nil)
	db.For(u.ID).AddDiscordChannel(ctx, "111111111111111111", "")
	if err := db.Admin().DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM user_features WHERE user_id = ?`, u.ID); n != 0 {
		t.Fatalf("%d feature rows outlived the user", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM user_discord_channels WHERE user_id = ?`, u.ID); n != 0 {
		t.Fatalf("%d channel rows outlived the user", n)
	}
}

func TestDiscordWanted(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, db *DB)
		want  bool
	}{
		{"no users", func(t *testing.T, db *DB) {}, false},
		{"active enabled linked", func(t *testing.T, db *DB) {
			u := wantedUser(t, db, true)
			db.Admin().Link(ctx, u.ID, "discord", "1")
		}, true},
		{"active enabled unexpired code only", func(t *testing.T, db *DB) {
			u := wantedUser(t, db, true)
			mustCreateLinkCode(t, db.For(u.ID), "code", time.Hour)
		}, true},
		{"expired code only", func(t *testing.T, db *DB) {
			u := wantedUser(t, db, true)
			mustCreateLinkCode(t, db.For(u.ID), "code", -time.Hour)
		}, false},
		{"linked to another connector only", func(t *testing.T, db *DB) {
			u := wantedUser(t, db, true)
			db.Admin().Link(ctx, u.ID, "email", "j@example.com")
		}, false},
		{"disabled feature", func(t *testing.T, db *DB) {
			u := wantedUser(t, db, false)
			db.Admin().Link(ctx, u.ID, "discord", "1")
		}, false},
		{"no feature row", func(t *testing.T, db *DB) {
			u := mustCreate(t, db, "jake")
			db.Admin().Link(ctx, u.ID, "discord", "1")
		}, false},
		{"disabled user", func(t *testing.T, db *DB) {
			u := wantedUser(t, db, true)
			db.Admin().Link(ctx, u.ID, "discord", "1")
			db.For(u.ID).SetStatus(ctx, StatusDisabled)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := open(t)
			tc.setup(t, db)
			got, err := db.Admin().DiscordWanted(ctx)
			if err != nil || got != tc.want {
				t.Fatalf("DiscordWanted() = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func wantedUser(t *testing.T, db *DB, discord bool) User {
	t.Helper()
	u, err := db.Admin().CreateUser(context.Background(), "jake", settings("Jake"), map[string]bool{"discord": discord}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
