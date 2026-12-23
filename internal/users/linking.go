package users

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/internal/store"
)

const LinkCodeTTL = 15 * time.Minute

const linkCodePrefix = "TOBEE-"

// 32 symbols, so a random byte masked to 5 bits picks one without bias. I, O, 0
// and 1 are left out because they read alike.
const linkAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

var linkCodeRe = regexp.MustCompile(`(?i)\btobee-([a-z0-9]{4})-([a-z0-9]{4})\b`)

var ErrLinkCode = errors.New("that link code isn't valid or has expired")

func FindLinkCode(text string) (string, bool) {
	m := linkCodeRe.FindStringSubmatch(text)
	if m == nil {
		return "", false
	}
	return strings.ToUpper(linkCodePrefix + m[1] + "-" + m[2]), true
}

func (s *Service) StartLink(ctx context.Context, userID string) (string, time.Time, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", time.Time{}, err
	}
	sym := make([]byte, len(b))
	for i, v := range b {
		sym[i] = linkAlphabet[v&31]
	}
	code := linkCodePrefix + string(sym[:4]) + "-" + string(sym[4:])
	expires := time.Now().Add(LinkCodeTTL)
	if err := s.DB.For(userID).CreateLinkCode(ctx, hashLinkCode(code), expires); err != nil {
		return "", time.Time{}, err
	}
	slog.Info("users: link started", "user", userID, "expires", expires)
	return code, expires, nil
}

func (s *Service) PendingLink(ctx context.Context, userID string) (time.Time, bool) {
	exp, err := s.DB.For(userID).PendingLinkCode(ctx)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Warn("users: pending link unreadable", "user", userID, "err", err)
		}
		return time.Time{}, false
	}
	return exp, true
}

// The connector must have authenticated account as the sender of the code; the
// code proves the sender also holds the web sign-in.
func (s *Service) ConfirmLink(ctx context.Context, connector, account, code string) (store.Integration, error) {
	in, err := s.DB.Admin().ConfirmLink(ctx, hashLinkCode(code), connector, account)
	if errors.Is(err, store.ErrNotFound) {
		return store.Integration{}, ErrLinkCode
	}
	if err != nil {
		return store.Integration{}, err
	}
	s.Adopt(in.UserID, scope.UserScope{Connector: in.Connector, User: in.AccountID}.Dir())
	slog.Info("users: account linked", "user", in.UserID, "connector", in.Connector, "account", in.AccountID, "verified", true)
	return in, nil
}

func (s *Service) RevokeLinkCode(ctx context.Context, code string) error {
	return s.DB.Admin().DeleteLinkCode(ctx, hashLinkCode(code))
}

func hashLinkCode(code string) string {
	h := sha256.Sum256([]byte(strings.ToUpper(code)))
	return hex.EncodeToString(h[:])
}
