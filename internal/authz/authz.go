package authz

import (
	"context"
	"slices"

	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
)

const discordConnector = "discord"

type Reason string

const (
	UnknownAccount    Reason = "unknown_account"
	DisabledUser      Reason = "disabled_user"
	FeatureDisabled   Reason = "feature_disabled"
	ChannelNotAllowed Reason = "channel_not_allowed"
)

type Decision struct {
	Allow  bool
	Reason Reason
	User   store.User
}

type Users interface {
	Current(ctx context.Context, person string) (store.User, bool)
}

type Checker struct {
	Users Users
}

// Steps run in order and stop at the first failure; the order is part of the contract (PWS-115 C5).
func (c *Checker) Admit(ctx context.Context, ev event.Event) Decision {
	if !users.IsUserID(ev.Actor.Person) {
		return Decision{Reason: UnknownAccount}
	}
	u, ok := c.Users.Current(ctx, ev.Actor.Person)
	if !ok {
		return Decision{Reason: UnknownAccount}
	}
	if u.Status != store.StatusActive {
		return Decision{Reason: DisabledUser, User: u}
	}
	if _, registered := users.FeatureByKey(ev.Origin.Connector); registered && !users.Enabled(u, ev.Origin.Connector) {
		return Decision{Reason: FeatureDisabled, User: u}
	}
	if ev.Origin.Connector == discordConnector && len(ev.Rooms) > 0 && !sharesRoom(ev.Rooms, u.DiscordChannels) {
		return Decision{Reason: ChannelNotAllowed, User: u}
	}
	return Decision{Allow: true, User: u}
}

func sharesRoom(rooms, allowed []string) bool {
	for _, r := range rooms {
		if slices.Contains(allowed, r) {
			return true
		}
	}
	return false
}
