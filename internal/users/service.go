// Package users is user management: creating and provisioning users, who may
// change which settings, linking connector accounts, and passwords (D-056).
// The web app and the `tobee user` command both go through Service, so the
// rules live in one place; storage is internal/store.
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

// ErrForbidden: the acting user may not do this.
var ErrForbidden = errors.New("not permitted")

// Operator is who the `tobee user` command acts as: an owner who is no user.
var Operator = store.User{ID: "operator", Login: "operator", Settings: store.Settings{Role: store.RoleOwner}}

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
	Role        string
	Password    string // empty: can't sign in to the web app until one is set
}

var loginRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// Create inserts the user with default settings and provisions their memory
// folder in the same transaction (D-056).
func (s *Service) Create(ctx context.Context, n NewUser) (store.User, error) {
	login := strings.ToLower(strings.TrimSpace(n.Login))
	if !loginRe.MatchString(login) {
		return store.User{}, fmt.Errorf("login must be 1-32 characters of a-z, 0-9, '.', '_' or '-'")
	}
	if n.Role == "" {
		n.Role = store.RoleMember
	}
	set := store.Settings{
		DisplayName: strings.TrimSpace(n.DisplayName),
		Role:        n.Role,
		Status:      store.StatusActive,
		Timezone:    s.defaultTimezone(),
		Locale:      "en-US",
	}
	if set.DisplayName == "" {
		set.DisplayName = login
	}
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
	slog.Info("users: user created", "user", u.ID, "login", u.Login, "role", u.Role)
	return u, nil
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

// Update applies set to target on behalf of actor, at the version the form
// was read at. Members may change their own name, zone and locale; only an
// owner changes roles, status and flags, and the last active owner can't be
// demoted or disabled.
func (s *Service) Update(ctx context.Context, actor store.User, targetID string, version int64, set store.Settings) (store.User, error) {
	h := s.DB.For(targetID)
	cur, err := h.Get(ctx)
	if err != nil {
		return store.User{}, err
	}
	if actor.Role != store.RoleOwner {
		if actor.ID != targetID {
			return store.User{}, ErrForbidden
		}
		set.Role, set.Status, set.FeatureFlags = cur.Role, cur.Status, cur.FeatureFlags
	}
	set.DisplayName = strings.TrimSpace(set.DisplayName)
	if err := validate(set); err != nil {
		return store.User{}, err
	}
	losesOwner := cur.Role == store.RoleOwner && cur.Status == store.StatusActive &&
		(set.Role != store.RoleOwner || set.Status != store.StatusActive)
	if losesOwner {
		if err := s.keepAnOwner(ctx); err != nil {
			return store.User{}, err
		}
	}
	u, err := h.UpdateSettings(ctx, version, set)
	if err != nil {
		return store.User{}, err
	}
	slog.Info("users: settings updated", "user", u.ID, "by", actor.ID, "version", u.Version)
	return u, nil
}

// Delete removes a user's row, linked accounts and logins. Their memory
// folder is left on disk: deleting what a person told tobee is not something
// a form click should do irreversibly.
func (s *Service) Delete(ctx context.Context, actor store.User, targetID string) error {
	if actor.Role != store.RoleOwner {
		return ErrForbidden
	}
	if actor.ID == targetID {
		return fmt.Errorf("you can't delete yourself")
	}
	u, err := s.DB.Admin().User(ctx, targetID)
	if err != nil {
		return err
	}
	if u.Role == store.RoleOwner && u.Status == store.StatusActive {
		if err := s.keepAnOwner(ctx); err != nil {
			return err
		}
	}
	if err := s.DB.Admin().DeleteUser(ctx, targetID); err != nil {
		return err
	}
	slog.Info("users: user deleted", "user", targetID, "by", actor.ID, "memory_kept", MemoryDir(targetID))
	return nil
}

func (s *Service) keepAnOwner(ctx context.Context) error {
	n, err := s.DB.Admin().CountOwners(ctx)
	if err != nil {
		return err
	}
	if n <= 1 {
		return fmt.Errorf("there must be at least one active owner")
	}
	return nil
}

// Link attaches a connector account to a user. Only an owner links accounts:
// a self-service link would let anyone claim someone else's Discord ID until
// linking is verified. A folder the account had before it was linked is
// merged into the user's.
func (s *Service) Link(ctx context.Context, actor store.User, targetID, connector, account string) (store.Integration, error) {
	if actor.Role != store.RoleOwner {
		return store.Integration{}, ErrForbidden
	}
	in, err := s.DB.Admin().Link(ctx, targetID, connector, account)
	if err != nil {
		return store.Integration{}, err
	}
	s.Adopt(targetID, scope.UserScope{Connector: in.Connector, User: in.AccountID}.Dir())
	slog.Info("users: account linked", "user", targetID, "connector", in.Connector, "account", in.AccountID, "by", actor.ID)
	return in, nil
}

func (s *Service) Unlink(ctx context.Context, actor store.User, targetID string, integrationID int64) error {
	if actor.Role != store.RoleOwner {
		return ErrForbidden
	}
	if err := s.DB.Admin().Unlink(ctx, targetID, integrationID); err != nil {
		return err
	}
	slog.Info("users: account unlinked", "user", targetID, "integration", integrationID, "by", actor.ID)
	return nil
}

// SetPassword sets target's password. Members set only their own.
func (s *Service) SetPassword(ctx context.Context, actor store.User, targetID, password string) error {
	if actor.Role != store.RoleOwner && actor.ID != targetID {
		return ErrForbidden
	}
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	return s.DB.For(targetID).SetPasswordHash(ctx, hash)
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

// ValidLogin reports whether login is usable as-is.
func ValidLogin(login string) bool { return loginRe.MatchString(login) }

// DefaultSettings are what a new user starts with.
func (s *Service) DefaultSettings(displayName string) store.Settings {
	return store.Settings{DisplayName: displayName, Role: store.RoleMember, Status: store.StatusActive,
		Timezone: s.defaultTimezone(), Locale: "en-US"}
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
	if set.Role != store.RoleOwner && set.Role != store.RoleMember {
		return fmt.Errorf("role must be owner or member")
	}
	if set.Status != store.StatusActive && set.Status != store.StatusDisabled {
		return fmt.Errorf("status must be active or disabled")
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
