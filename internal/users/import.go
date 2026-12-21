package users

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/runyanjake/tobee/internal/identity"
	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/internal/session"
	"github.com/runyanjake/tobee/internal/store"
)

// ImportIdentities turns each IDENTITY_<NAME> env entry into a user once
// (D-059): the user gets the name as login, the accounts as integrations,
// the person's memory folder and saved session. A person any of whose
// accounts is already linked has been imported and is skipped, so this runs
// safely on every boot until the env entries are removed.
func (s *Service) ImportIdentities(ctx context.Context, dir *identity.Directory, sessionsDir string) error {
	var errs []error
	for name, accounts := range dir.People() {
		if err := s.importPerson(ctx, name, accounts, sessionsDir); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) importPerson(ctx context.Context, name string, accounts []string, sessionsDir string) error {
	admin := s.DB.Admin()
	for _, acct := range accounts {
		conn, id := splitAccount(acct)
		if _, err := admin.Resolve(ctx, conn, id); err == nil {
			return nil // already imported
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	if !loginRe.MatchString(name) {
		return fmt.Errorf("name can't be a login; create this user by hand")
	}
	oldDir := "users/" + name
	set := store.Settings{DisplayName: name, Role: store.RoleMember, Status: store.StatusActive,
		Timezone: s.defaultTimezone(), Locale: "en-US"}
	u, err := admin.CreateUser(ctx, name, set, func(id string) error {
		if s.Memory != nil && s.Memory.DirExists(oldDir) {
			return s.Memory.Rename(oldDir, MemoryDir(id))
		}
		return s.provision(id)
	})
	if err != nil {
		return err
	}
	if err := session.Rekey(sessionsDir, name, u.ID, oldDir, MemoryDir(u.ID)); err != nil {
		slog.Warn("users: session not carried over", "user", u.ID, "err", err)
	}
	for _, acct := range accounts {
		conn, id := splitAccount(acct)
		if _, err := admin.Link(ctx, u.ID, conn, id); err != nil {
			return fmt.Errorf("link %s: %w", acct, err)
		}
		legacy := scope.UserScope{Connector: conn, User: id}
		s.adopt(u.ID, legacy.Dir())
		if err := session.Rekey(sessionsDir, acct, u.ID, legacy.Dir(), MemoryDir(u.ID)); err != nil {
			slog.Warn("users: account session not carried over", "user", u.ID, "account", acct, "err", err)
		}
	}
	slog.Info("users: identity imported", "user", u.ID, "login", name, "accounts", len(accounts))
	return nil
}

func splitAccount(acct string) (string, string) {
	conn, id, _ := strings.Cut(acct, ":")
	return conn, id
}
