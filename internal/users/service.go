// Package users is user management: creating and provisioning users,
// validating settings, linking connector accounts, and passwords (D-056).
//
// Every user is an independent silo (D-063): there are no roles and no user
// acts on another. The web app only ever passes the signed-in user's own ID;
// the backend (`tobee user`) passes whichever user it means. Storage is
// internal/store.
package users

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/runyanjake/tobee/internal/sandboxfs"
	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/internal/store"
)

// Service applies user-management rules on top of the store.
type Service struct {
	DB *store.DB
	// Memory is the memory root; each user gets users/<id>/ in it. Nil skips
	// provisioning (tests of rules that don't touch files).
	Memory *sandboxfs.FS
	// DefaultTimezone is what a new user starts with: the instance TZ (D-055).
	DefaultTimezone string
}

// NewUser is what creating a user takes.
type NewUser struct {
	Login       string
	DisplayName string
	Password    string // empty: can't sign in to the web app until one is set
}

var loginRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// ValidLogin reports whether login is usable as-is.
func ValidLogin(login string) bool { return loginRe.MatchString(login) }

// Create inserts the user with default settings and provisions their memory
// folder in the same transaction (D-056).
func (s *Service) Create(ctx context.Context, n NewUser) (store.User, error) {
	login := strings.ToLower(strings.TrimSpace(n.Login))
	if !loginRe.MatchString(login) {
		return store.User{}, fmt.Errorf("login must be 1-32 characters of a-z, 0-9, '.', '_' or '-'")
	}
	name := strings.TrimSpace(n.DisplayName)
	if name == "" {
		name = login
	}
	set := s.DefaultSettings(name)
	if err := validate(set); err != nil {
		return store.User{}, err
	}
	var hash string
	if n.Password != "" {
		var err error
		if hash, err = HashPassword(n.Password); err != nil {
			return store.User{}, err
		}
	}
	u, err := s.DB.Admin().CreateUser(ctx, login, set, s.Provision)
	if err != nil {
		return store.User{}, err
	}
	if hash != "" {
		if err := s.DB.For(u.ID).SetPasswordHash(ctx, hash); err != nil {
			return store.User{}, err
		}
	}
	slog.Info("users: user created", "user", u.ID, "login", u.Login)
	return u, nil
}

// SignUp is self-service creation from the web app: a password is required,
// since it is the only way back in.
func (s *Service) SignUp(ctx context.Context, n NewUser) (store.User, error) {
	if n.Password == "" {
		return store.User{}, fmt.Errorf("a password is required")
	}
	if _, err := HashPassword(n.Password); err != nil {
		return store.User{}, err // validate before the row exists
	}
	return s.Create(ctx, n)
}

// DefaultSettings are what a new user starts with.
func (s *Service) DefaultSettings(displayName string) store.Settings {
	return store.Settings{DisplayName: displayName, Timezone: s.defaultTimezone(), Locale: "en-US"}
}

// Provision creates the user's memory folder (D-056).
func (s *Service) Provision(id string) error {
	if s.Memory == nil {
		return nil
	}
	return s.Memory.MkdirAll(MemoryDir(id))
}

// MemoryDir is the user's memory-relative tree: the same path the memory
// server derives from a turn's scope.
func MemoryDir(userID string) string {
	return scope.UserScope{User: userID, Person: userID}.Dir()
}

// Update writes the user's own settings, at the version the form was read at.
func (s *Service) Update(ctx context.Context, userID string, version int64, set store.Settings) (store.User, error) {
	set.DisplayName = strings.TrimSpace(set.DisplayName)
	set.Timezone = strings.TrimSpace(set.Timezone)
	set.Locale = strings.TrimSpace(set.Locale)
	if err := validate(set); err != nil {
		return store.User{}, err
	}
	u, err := s.DB.For(userID).UpdateSettings(ctx, version, set)
	if err != nil {
		return store.User{}, err
	}
	slog.Info("users: settings updated", "user", u.ID, "version", u.Version)
	return u, nil
}

// SetStatus enables or disables a user. Backend only: a disabled user can't
// sign in and the agent ignores their messages.
func (s *Service) SetStatus(ctx context.Context, userID, status string) error {
	if status != store.StatusActive && status != store.StatusDisabled {
		return fmt.Errorf("status must be active or disabled")
	}
	if err := s.DB.For(userID).SetStatus(ctx, status); err != nil {
		return err
	}
	slog.Info("users: status changed", "user", userID, "status", status)
	return nil
}

// Delete removes a user's row, linked accounts and logins. Their memory
// folder is left on disk: deleting what a person told tobee is not something
// a form click should do irreversibly.
func (s *Service) Delete(ctx context.Context, userID string) error {
	if err := s.DB.Admin().DeleteUser(ctx, userID); err != nil {
		return err
	}
	slog.Info("users: user deleted", "user", userID, "memory_kept", MemoryDir(userID))
	return nil
}

// Link attaches a connector account to a user. Backend only until linking is
// verified (PWS-111): a self-service link would let anyone claim someone
// else's Discord ID, and with it that account's memory. A folder the account
// had before it was linked is merged into the user's.
func (s *Service) Link(ctx context.Context, userID, connector, account string) (store.Integration, error) {
	in, err := s.DB.Admin().Link(ctx, userID, connector, account)
	if err != nil {
		return store.Integration{}, err
	}
	s.Adopt(userID, scope.UserScope{Connector: in.Connector, User: in.AccountID}.Dir())
	slog.Info("users: account linked", "user", userID, "connector", in.Connector, "account", in.AccountID)
	return in, nil
}

// Unlink removes one of the user's own linked accounts.
func (s *Service) Unlink(ctx context.Context, userID string, integrationID int64) error {
	if err := s.DB.Admin().Unlink(ctx, userID, integrationID); err != nil {
		return err
	}
	slog.Info("users: account unlinked", "user", userID, "integration", integrationID)
	return nil
}

// SetPassword sets the user's password and signs out their browsers.
func (s *Service) SetPassword(ctx context.Context, userID, password string) error {
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	return s.DB.For(userID).SetPasswordHash(ctx, hash)
}

// Authenticate checks a login and password. A disabled user, an unknown
// login and a wrong password all fail the same way.
func (s *Service) Authenticate(ctx context.Context, login, password string) (store.User, error) {
	u, hash, err := s.DB.Admin().Credentials(ctx, login)
	if err != nil || !CheckPassword(hash, password) || u.Status != store.StatusActive {
		return store.User{}, errBadLogin
	}
	return u, nil
}

var errBadLogin = errors.New("wrong login or password")

// Adopt moves the files of a folder kept under a connector account into the
// user's tree. A name the user already has is left in place and logged, so
// nothing is overwritten.
func (s *Service) Adopt(userID, legacy string) {
	if s.Memory == nil || !s.Memory.DirExists(legacy) {
		return
	}
	files, err := s.Memory.List(legacy)
	if err != nil {
		slog.Error("users: legacy folder unreadable", "user", userID, "folder", legacy, "err", err)
		return
	}
	target := MemoryDir(userID)
	for _, f := range files {
		to := target + strings.TrimPrefix(f, legacy)
		if err := s.Memory.Rename(f, to); err != nil {
			slog.Warn("users: file not merged; merge by hand", "user", userID, "from", f, "to", to, "err", err)
		}
	}
	slog.Info("users: account folder merged", "user", userID, "from", legacy, "to", target, "files", len(files))
}

func (s *Service) defaultTimezone() string {
	if s.DefaultTimezone != "" {
		return s.DefaultTimezone
	}
	return "UTC"
}

func validate(set store.Settings) error {
	if set.DisplayName == "" || len(set.DisplayName) > 64 {
		return fmt.Errorf("display name must be 1-64 characters")
	}
	if _, err := time.LoadLocation(set.Timezone); err != nil || set.Timezone == "" {
		return fmt.Errorf("unknown time zone %q", set.Timezone)
	}
	if !localeRe.MatchString(set.Locale) {
		return fmt.Errorf("locale must look like en-US")
	}
	return nil
}

var localeRe = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
