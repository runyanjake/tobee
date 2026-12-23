package scope

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/runyanjake/tobee/internal/event"
)

const MetaKey = "tobee/scope"

type UserScope struct {
	Connector string `json:"connector"`
	User      string `json:"user,omitempty"`
	Person    string `json:"person,omitempty"`
	UserName  string `json:"userName,omitempty"`
	Channel   string `json:"channel"`
	Thread    string `json:"thread,omitempty"`
}

func FromEvent(e event.Event) UserScope {
	return UserScope{
		Connector: e.Origin.Connector,
		User:      e.Actor.ID,
		Person:    e.Actor.Person,
		UserName:  e.Actor.Name,
		Channel:   e.Origin.Channel,
		Thread:    e.Origin.Thread,
	}
}

func (s UserScope) Address() event.Address {
	return event.Address{Connector: s.Connector, Channel: s.Channel, Thread: s.Thread}
}

func (s UserScope) HasUser() bool { return s.User != "" }

func (s UserScope) Key() string {
	if !s.HasUser() {
		return ""
	}
	if s.Person == "" {
		return sanitize(s.Connector) + "/" + sanitize(s.User)
	}
	conn, acct, ok := strings.Cut(s.Person, ":")
	if !ok {
		return sanitize(s.Person)
	}
	return sanitize(conn) + "/" + sanitize(acct)
}

func (s UserScope) Dir() string {
	if !s.HasUser() {
		return ""
	}
	return "users/" + s.Key()
}

type ctxKey struct{}

func With(ctx context.Context, s UserScope) context.Context {
	return context.WithValue(ctx, ctxKey{}, s)
}

func From(ctx context.Context) (UserScope, bool) {
	s, ok := ctx.Value(ctxKey{}).(UserScope)
	return s, ok
}

func (s UserScope) ToMeta() map[string]any {
	return map[string]any{
		"connector": s.Connector,
		"user":      s.User,
		"person":    s.Person,
		"userName":  s.UserName,
		"channel":   s.Channel,
		"thread":    s.Thread,
	}
}

func FromMeta(meta map[string]any) (UserScope, bool) {
	raw, ok := meta[MetaKey]
	if !ok {
		return UserScope{}, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return UserScope{}, false
	}
	var s UserScope
	if err := json.Unmarshal(b, &s); err != nil {
		return UserScope{}, false
	}
	return s, true
}

func sanitize(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return b.String()
}
