package ingest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runyanjake/tobee/internal/authz"
	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/store"
)

type sink struct {
	mu  sync.Mutex
	got []event.Event
}

func (s *sink) Enqueue(ev event.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, ev)
	return nil
}

func (s *sink) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.got)
}

type fixed struct {
	name   string
	events []event.Event
}

func (f fixed) Name() string { return f.name }

func (f fixed) Run(ctx context.Context, emit Emit) error {
	for _, ev := range f.events {
		emit(ev)
	}
	<-ctx.Done()
	return nil
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEngineDedupsAndAllowlists(t *testing.T) {
	s := &sink{}
	e := New(s)
	e.Allow("mail", []string{"Me@Example.com"})
	_ = e.Register(fixed{name: "mail", events: []event.Event{
		{ID: "1", Actor: event.Actor{ID: "me@example.com"}, Content: "hi"},
		{ID: "1", Actor: event.Actor{ID: "me@example.com"}, Content: "hi again"},
		{ID: "2", Actor: event.Actor{ID: "spam@example.com"}, Content: "buy"},
		{ID: "3", Content: "no actor"},
	}})

	ctx, cancel := context.WithCancel(context.Background())
	e.Start(ctx)
	waitFor(t, func() bool { return s.len() == 2 })
	cancel()
	e.Wait()

	if s.got[0].Source != "mail" || s.got[0].Content != "hi" || s.got[1].ID != "3" {
		t.Fatalf("admitted = %+v", s.got)
	}
}

type flaky struct {
	mu   sync.Mutex
	runs int
}

func (f *flaky) Name() string { return "flaky" }

func (f *flaky) Run(ctx context.Context, emit Emit) error {
	f.mu.Lock()
	f.runs++
	first := f.runs == 1
	f.mu.Unlock()
	if first {
		return errors.New("connection refused")
	}
	emit(event.Event{ID: "ok"})
	<-ctx.Done()
	return nil
}

func TestEngineRestartsFailedSource(t *testing.T) {
	s := &sink{}
	e := New(s)
	_ = e.Register(&flaky{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.Start(ctx)
	waitFor(t, func() bool { return s.len() == 1 })
}

func TestEngineRegisterWhileRunning(t *testing.T) {
	s := &sink{}
	e := New(s)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.Start(ctx)

	if err := e.Register(fixed{name: "late", events: []event.Event{{ID: "x"}}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return s.len() == 1 })
	if err := e.Register(fixed{name: "late"}); err == nil {
		t.Fatal("duplicate source name accepted")
	}
	if err := e.Unregister("late"); err != nil {
		t.Fatal(err)
	}
	if n := len(e.Names()); n != 0 {
		t.Fatalf("%d sources after unregister", n)
	}
}

type directory map[string]store.User

func (d directory) Current(_ context.Context, person string) (store.User, bool) {
	u, ok := d[person]
	return u, ok
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestEngineAdmitsThroughAuthz(t *testing.T) {
	dir := directory{
		"u-jake": {ID: "u-jake", Status: store.StatusActive, Features: map[string]bool{"discord": true}, DiscordChannels: []string{"chan-a"}},
		"u-off":  {ID: "u-off", Status: store.StatusActive, Features: map[string]bool{"discord": false}},
		"u-gone": {ID: "u-gone", Status: store.StatusDisabled},
	}
	people := map[string]string{"111": "u-jake", "222": "u-off", "333": "u-gone"}
	discordMsg := func(id, actor string, rooms ...string) event.Event {
		return event.Event{ID: id, Kind: event.KindMessage, Actor: event.Actor{ID: actor},
			Origin: event.Address{Connector: "discord", Channel: "c"}, Rooms: rooms}
	}
	tests := []struct {
		name   string
		source string
		ev     event.Event
		reason string
	}{
		{"linked dm", "discord", discordMsg("1", "111"), ""},
		{"linked in a configured channel", "discord", discordMsg("2", "111", "chan-a"), ""},
		{"thread under a configured channel", "discord", discordMsg("3", "111", "thread", "chan-a"), ""},
		{"unlinked sender", "discord", discordMsg("4", "999"), "unknown_account"},
		{"unlinked email sender", "email", event.Event{ID: "5", Actor: event.Actor{ID: "x@y.z"}, Origin: event.Address{Connector: "email"}}, "unknown_account"},
		{"disabled user", "discord", discordMsg("6", "333"), "disabled_user"},
		{"discord off", "discord", discordMsg("7", "222"), "feature_disabled"},
		{"channel not configured", "discord", discordMsg("8", "111", "chan-b"), "channel_not_allowed"},
		{"scheduler job bound for discord with the feature off", "scheduler",
			event.Event{ID: "9", Kind: event.KindTimer, Actor: event.Actor{Person: "u-off"}, Origin: event.Address{Connector: "discord", Channel: "c"}}, "feature_disabled"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			s := &sink{}
			e := New(s)
			e.SetIdentities(func(connector, account string) string {
				if id, ok := people[account]; ok {
					return id
				}
				return connector + ":" + account
			})
			e.SetAuthz(&authz.Checker{Users: dir})
			r := &running{src: fixed{name: tc.source}}
			e.admit(r, tc.ev)

			denials := strings.Count(logs.String(), `msg="authz: denied"`)
			if tc.reason == "" {
				if s.len() != 1 || r.admitted != 1 || r.dropped != 0 || denials != 0 {
					t.Fatalf("enqueued=%d admitted=%d dropped=%d denials=%d, want admitted", s.len(), r.admitted, r.dropped, denials)
				}
				return
			}
			if s.len() != 0 || r.dropped != 1 || denials != 1 {
				t.Fatalf("enqueued=%d dropped=%d denials=%d, want one drop\n%s", s.len(), r.dropped, denials, logs)
			}
			for _, field := range []string{"stage=admission", "reason=" + tc.reason, "source=" + tc.source, "connector=" + tc.ev.Origin.Connector, "user=", "actor="} {
				if !strings.Contains(logs.String(), field) {
					t.Fatalf("log missing %q:\n%s", field, logs)
				}
			}
		})
	}
}

func TestEngineWithoutAuthzAdmitsUnlinked(t *testing.T) {
	s := &sink{}
	e := New(s)
	r := &running{src: fixed{name: "discord"}}
	e.admit(r, event.Event{ID: "1", Actor: event.Actor{ID: "999"}, Origin: event.Address{Connector: "discord"}})
	if s.len() != 1 || r.admitted != 1 {
		t.Fatalf("enqueued=%d admitted=%d, want 1", s.len(), r.admitted)
	}
}

func TestEngineAuthzSkipsActorlessNotifications(t *testing.T) {
	s := &sink{}
	e := New(s)
	e.SetAuthz(&authz.Checker{Users: directory{}})
	r := &running{src: fixed{name: "mcp:feed"}}
	e.admit(r, event.Event{ID: "1", Kind: event.KindNotification, Origin: event.Address{Connector: "discord", Channel: "c"}})
	if s.len() != 1 || r.dropped != 0 {
		t.Fatalf("enqueued=%d dropped=%d, want the notification admitted", s.len(), r.dropped)
	}
}
