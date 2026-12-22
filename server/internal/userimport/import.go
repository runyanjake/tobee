// Package userimport turns legacy IDENTITY_<NAME> env entries into users
// once (D-059). It lives with the agent because it also moves the agent's
// saved sessions; the web app never imports.
package userimport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/users"
	"github.com/runyanjake/tobee/server/internal/identity"
	"github.com/runyanjake/tobee/server/internal/session"
)

// Import creates a user for each env-linked person, with the name as login,
// the accounts as integrations, and the person's memory folder and saved
// session. A person any of whose accounts is already linked has been
// imported and is skipped, so this runs safely on every boot until the env
// entries are removed.
func Import(ctx context.Context, svc *users.Service, dir *identity.Directory, sessionsDir string) error {
	var errs []error
	for name, accounts := range dir.People() {
		if err := importPerson(ctx, svc, name, accounts, sessionsDir); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func importPerson(ctx context.Context, svc *users.Service, name string, accounts []string, sessionsDir string) error {
	admin := svc.DB.Admin()
	for _, acct := range accounts {
		conn, id, _ := strings.Cut(acct, ":")
		if _, err := admin.Resolve(ctx, conn, id); err == nil {
			return nil // already imported
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	if !users.ValidLogin(name) {
		return fmt.Errorf("name can't be a login; create this user by hand")
	}
	oldDir := "users/" + name
	u, err := admin.CreateUser(ctx, name, svc.DefaultSettings(name), func(id string) error {
		if svc.Memory != nil && svc.Memory.DirExists(oldDir) {
			return svc.Memory.Rename(oldDir, users.MemoryDir(id))
		}
		return svc.Provision(id)
	})
	if err != nil {
		return err
	}
	newDir := users.MemoryDir(u.ID)
	if err := session.Rekey(sessionsDir, name, u.ID, oldDir, newDir); err != nil {
		slog.Warn("users: session not carried over", "user", u.ID, "err", err)
	}
	for _, acct := range accounts {
		conn, id, _ := strings.Cut(acct, ":")
		if _, err := admin.Link(ctx, u.ID, conn, id); err != nil {
			return fmt.Errorf("link %s: %w", acct, err)
		}
		legacy := scope.UserScope{Connector: conn, User: id}.Dir()
		svc.Adopt(u.ID, legacy)
		if err := session.Rekey(sessionsDir, acct, u.ID, legacy, newDir); err != nil {
			slog.Warn("users: account session not carried over", "user", u.ID, "account", acct, "err", err)
		}
	}
	slog.Info("users: identity imported", "user", u.ID, "login", name, "accounts", len(accounts))
	return nil
}
