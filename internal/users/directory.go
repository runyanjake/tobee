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

type Directory struct {
	db *store.DB

	mu    sync.Mutex
	cache map[string]store.User
}

func NewDirectory(db *store.DB) *Directory {
	return &Directory{db: db, cache: map[string]store.User{}}
}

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

func IsUserID(person string) bool { return strings.HasPrefix(person, "u-") }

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
			// A briefly unreadable database must not stop a turn; the cached
			// settings are the best answer.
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

func Location(u store.User, fallback *time.Location) *time.Location {
	if loc, err := time.LoadLocation(u.Timezone); err == nil && u.Timezone != "" {
		return loc
	}
	return fallback
}

func (d *Directory) Location(ctx context.Context, person string) *time.Location {
	u, ok := d.Current(ctx, person)
	if !ok {
		return time.Local
	}
	return Location(u, time.Local)
}
