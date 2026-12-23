package authz

import (
	"context"
	"testing"

	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/store"
)

type fakeUsers map[string]store.User

func (f fakeUsers) Current(_ context.Context, person string) (store.User, bool) {
	u, ok := f[person]
	return u, ok
}

func TestAdmit(t *testing.T) {
	dir := fakeUsers{
		"u-active": {ID: "u-active", Status: store.StatusActive,
			Features: map[string]bool{"discord": true, "email": true}, DiscordChannels: []string{"chan-a"}},
		"u-disabled":   {ID: "u-disabled", Status: store.StatusDisabled, Features: map[string]bool{"discord": true}},
		"u-discordoff": {ID: "u-discordoff", Status: store.StatusActive, Features: map[string]bool{"discord": false}},
		"u-defaults":   {ID: "u-defaults", Status: store.StatusActive},
	}
	c := &Checker{Users: dir}

	ev := func(person, connector string, rooms ...string) event.Event {
		return event.Event{Actor: event.Actor{ID: "acct", Person: person}, Origin: event.Address{Connector: connector}, Rooms: rooms}
	}
	tests := []struct {
		name string
		ev   event.Event
		want Reason
	}{
		{"unlinked discord sender", ev("discord:123", "discord"), UnknownAccount},
		{"unlinked email sender", ev("email:a@b.c", "email"), UnknownAccount},
		{"no person", ev("", "discord"), UnknownAccount},
		{"user id not in directory", ev("u-gone", "discord"), UnknownAccount},
		{"disabled user", ev("u-disabled", "discord"), DisabledUser},
		{"discord feature off", ev("u-discordoff", "discord"), FeatureDisabled},
		{"discord feature off blocks a scheduler event", event.Event{Source: "scheduler", Actor: event.Actor{Person: "u-discordoff"}, Origin: event.Address{Connector: "discord"}}, FeatureDisabled},
		{"email defaults off", ev("u-defaults", "email"), FeatureDisabled},
		{"discord defaults on", ev("u-defaults", "discord"), ""},
		{"email enabled", ev("u-active", "email"), ""},
		{"discord dm", ev("u-active", "discord"), ""},
		{"configured channel", ev("u-active", "discord", "chan-a"), ""},
		{"thread under a configured channel", ev("u-active", "discord", "thread-1", "chan-a"), ""},
		{"other channel", ev("u-active", "discord", "chan-b"), ChannelNotAllowed},
		{"server message with no channels configured", ev("u-defaults", "discord", "chan-a"), ChannelNotAllowed},
		{"unregistered connector skips the feature step", ev("u-discordoff", "mcp"), ""},
		{"rooms only scope discord", ev("u-active", "mcp", "chan-b"), ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := c.Admit(context.Background(), tc.ev)
			if d.Allow != (tc.want == "") || d.Reason != tc.want {
				t.Fatalf("Admit() = {Allow:%v Reason:%q}, want reason %q", d.Allow, d.Reason, tc.want)
			}
			if tc.want != UnknownAccount && d.User.ID != tc.ev.Actor.Person {
				t.Fatalf("Decision.User.ID = %q, want %q", d.User.ID, tc.ev.Actor.Person)
			}
		})
	}
}

func TestAdmitStopsAtFirstFailure(t *testing.T) {
	c := &Checker{Users: fakeUsers{"u-x": {ID: "u-x", Status: store.StatusDisabled, Features: map[string]bool{"discord": false}}}}
	ev := event.Event{Actor: event.Actor{Person: "u-x"}, Origin: event.Address{Connector: "discord"}, Rooms: []string{"nope"}}
	if d := c.Admit(context.Background(), ev); d.Reason != DisabledUser {
		t.Fatalf("Reason = %q, want %q", d.Reason, DisabledUser)
	}
}
