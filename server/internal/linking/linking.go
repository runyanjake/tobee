package linking

import (
	"context"
	"errors"
	"log/slog"

	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
)

// A connector calls it for each inbound message before emitting it. handled means
// the message carried a link code: send reply back and never emit the message.
// account must be the sender as the connector authenticated it; private is false
// when others could read the message.
type Linker func(ctx context.Context, account, text string, private bool) (reply string, handled bool)

type Confirmer struct {
	Users *users.Service
}

const (
	replyLinked   = "Linked. I'll know it's you when you write from this account."
	replyBadCode  = "That link code isn't valid or has expired. Start a new link from your tobee settings page."
	replyTaken    = "This account is already linked to a tobee account, so I didn't link it. Unlink it there first."
	replyFailed   = "I couldn't link this account just now. Try again in a minute."
	replyRevoked  = "Others can read this channel, so I cancelled that link code. Start a new link from your tobee settings page and send me the code in a direct message."
	replyNotSaved = "I couldn't cancel that link code. Start a new link from your tobee settings page to replace it."
)

func (c *Confirmer) For(connector string) Linker {
	return func(ctx context.Context, account, text string, private bool) (string, bool) {
		code, ok := users.FindLinkCode(text)
		if !ok {
			return "", false
		}
		// Anyone who reads a code first could link their own account to its
		// owner's memory.
		if !private {
			if err := c.Users.RevokeLinkCode(ctx, code); err != nil {
				slog.Error("linking: revoke failed", "connector", connector, "err", err)
				return replyNotSaved, true
			}
			slog.Warn("linking: code revoked", "connector", connector, "account", account, "reason", "not private")
			return replyRevoked, true
		}
		_, err := c.Users.ConfirmLink(ctx, connector, account, code)
		switch {
		case err == nil:
			return replyLinked, true
		case errors.Is(err, users.ErrLinkCode):
			slog.Warn("linking: code refused", "connector", connector, "account", account)
			return replyBadCode, true
		case errors.Is(err, store.ErrConflict):
			slog.Warn("linking: already linked", "connector", connector, "account", account)
			return replyTaken, true
		}
		slog.Error("linking: confirm failed", "connector", connector, "account", account, "err", err)
		return replyFailed, true
	}
}
