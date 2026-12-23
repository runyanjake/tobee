package authz

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
)

const (
	ReasonUnknownAccount = "unknown_account"
	ReasonDisabled       = "disabled"
	ReasonRateLimited    = "rate_limited"
	ReasonLookupFailed   = "lookup_failed"
)

const rateWindow = time.Hour

type Admission struct {
	users *users.Directory
	now   func() time.Time

	mu     sync.Mutex
	recent map[string][]time.Time
}

func NewAdmission(d *users.Directory) *Admission {
	return &Admission{users: d, now: time.Now, recent: map[string][]time.Time{}}
}

func (a *Admission) Admit(ctx context.Context, ev event.Event) (string, bool) {
	connector, account := ev.Origin.Connector, ev.Actor.ID
	id, err := a.users.Resolve(ctx, connector, account)
	if err != nil {
		reason := ReasonUnknownAccount
		if !errors.Is(err, store.ErrNotFound) {
			reason = ReasonLookupFailed
		}
		deny(ev, "", reason, err)
		return "", false
	}
	u, ok := a.users.Current(ctx, id)
	if !ok {
		deny(ev, id, ReasonUnknownAccount, nil)
		return "", false
	}
	if u.Status != store.StatusActive {
		deny(ev, id, ReasonDisabled, nil)
		return "", false
	}
	// A reminder the user already set is not a new request; dropping it would lose it.
	if ev.Kind != event.KindTimer && !a.take(id, u.TurnsPerHour) {
		deny(ev, id, ReasonRateLimited, nil)
		return "", false
	}
	return id, true
}

func (a *Admission) Known(ctx context.Context, connector, account string) bool {
	id, err := a.users.Resolve(ctx, connector, account)
	if err != nil {
		return false
	}
	u, ok := a.users.Current(ctx, id)
	return ok && u.Status == store.StatusActive
}

func (a *Admission) take(userID string, limit int) bool {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	kept := a.recent[userID][:0]
	for _, t := range a.recent[userID] {
		if now.Sub(t) < rateWindow {
			kept = append(kept, t)
		}
	}
	if len(kept) >= limit {
		a.recent[userID] = kept
		return false
	}
	a.recent[userID] = append(kept, now)
	return true
}

func deny(ev event.Event, userID, reason string, err error) {
	attrs := []any{"reason", reason, "source", ev.Source, "connector", ev.Origin.Connector,
		"account", ev.Actor.ID, "kind", ev.Kind}
	if userID != "" {
		attrs = append(attrs, "user", userID)
	}
	if err != nil {
		attrs = append(attrs, "err", err)
	}
	slog.Warn("authz: denied", attrs...)
}
