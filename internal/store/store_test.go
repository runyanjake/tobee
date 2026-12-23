package store

import (
	"context"
	"errors"
	"path/filepath"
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
	return Settings{DisplayName: name, Timezone: "UTC", Locale: "en-US"}
}

func mustCreate(t *testing.T, db *DB, login string) User {
	t.Helper()
	u, err := db.Admin().CreateUser(context.Background(), login, settings(login), nil)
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
	u, _ := db.Admin().CreateUser(context.Background(), "jake", settings("Jake"), nil)
	db.Close()
	db, err = Open(path) // migrations already applied: a no-op
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got, err := db.Admin().User(context.Background(), u.ID); err != nil || got.Login != "jake" {
		t.Fatalf("User() = %+v, %v", got, err)
	}
}

func TestCreateUserRollsBackWhenProvisioningFails(t *testing.T) {
	db := open(t)
	ctx := context.Background()
	var gotID string
	_, err := db.Admin().CreateUser(ctx, "jake", settings("Jake"), func(id string) error {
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

func TestLoginIsUnique(t *testing.T) {
	db := open(t)
	mustCreate(t, db, "jake")
	if _, err := db.Admin().CreateUser(context.Background(), "JAKE", settings("Other"), nil); !errors.Is(err, ErrConflict) {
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
	// A second editor still holding the old version loses, rather than overwriting.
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
	// One user's handle never sees another's rows.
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

// The agent and the web app may boot at the same moment on one database;
// each migration must run exactly once and neither may fail.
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

// Status is set from the backend; it moves the version so the agent sees it,
// and disabling signs the user out of the web app.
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
