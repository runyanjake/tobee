package users

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/runyanjake/tobee/internal/store"
)

// Directory is the agent's view of users: it resolves connector accounts to
// user IDs at ingest (D-051), and keeps each user's settings cached by
// version. Settings are edited elsewhere (the web app, the CLI, another
// process); Current re-reads them only when the stored version has moved.
type Directory struct {
	db *store.DB

	mu    sync.Mutex
	cache map[string]store.User
}

func NewDirectory(db *store.DB) *Directory {
	return &Directory{db: db, cache: map[string]store.User{}}
}

// Person returns the user ID a connector account is linked to. An unlinked
// account is its own person, "<connector>:<account>", until admission
// requires a user (D-053). Empty when there is no account.
func (d *Directory) Person(connector, account string) string {
	if account == "" {
		return ""
	}
	id, err := d.db.Admin().Resolve(context.Background(), connector, account)
	if err == nil {
		return id
	}
	if !errors.Is(err, store.ErrNotFound) {
		slog.Error("users: account lookup failed; treating as unlinked", "connector", connector, "err", err)
	}
	c, a := store.NormalizeAccount(connector, account)
	return c + ":" + a
}

// IsUserID reports whether person is a user ID rather than an unlinked account.
func IsUserID(person string) bool { return strings.HasPrefix(person, "u-") }

// Current returns the user's settings as of now. It costs one version read
// when the cache is fresh, and one row read when it isn't. False when person
// is not a user, or the user no longer exists.
func (d *Directory) Current(ctx context.Context, person string) (store.User, bool) {
	if !IsUserID(person) {
		return store.User{}, false
	}
	h := d.db.For(person)
	v, err := h.Version(ctx)
	if err != nil {
		d.mu.Lock()
		cached, ok := d.cache[person]
		if errors.Is(err, store.ErrNotFound) {
			delete(d.cache, person)
			ok = false
		}
		d.mu.Unlock()
		if !errors.Is(err, store.ErrNotFound) {
			// The database being briefly unreadable shouldn't stop a turn:
			// the last settings read are still the best answer.
			slog.Warn("users: version check failed; using cached settings", "user", person, "cached", ok, "err", err)
		}
		return cached, ok
	}
	d.mu.Lock()
	cached, ok := d.cache[person]
	d.mu.Unlock()
	if ok && cached.Version == v {
		return cached, true
	}
	u, err := h.Get(ctx)
	if err != nil {
		slog.Warn("users: settings reload failed", "user", person, "err", err)
		return cached, ok
	}
	d.mu.Lock()
	d.cache[person] = u
	d.mu.Unlock()
	slog.Info("users: settings refreshed", "user", person, "from", cached.Version, "to", u.Version)
	return u, true
}

// Location is the user's time zone (D-055), or fallback when it can't be loaded.
func Location(u store.User, fallback *time.Location) *time.Location {
	if loc, err := time.LoadLocation(u.Timezone); err == nil && u.Timezone != "" {
		return loc
	}
	return fallback
}
