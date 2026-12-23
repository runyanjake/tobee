package users

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/runyanjake/tobee/internal/sandboxfs"
	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/internal/store"
)

type Service struct {
	DB *store.DB

	Memory *sandboxfs.FS

	DefaultTimezone string
}

type NewUser struct {
	Email     string
	FirstName string
	LastName  string
	Password  string
}

const (
	maxEmailLen = 254
	maxNameLen  = 64
)

var errBadEmail = errors.New("enter a valid email address")

// Accepts only a bare address (no display name) with a dotted domain.
func validEmail(email string) error {
	if len(email) > maxEmailLen {
		return errBadEmail
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || addr.Name != "" {
		return errBadEmail
	}
	domain := email[strings.LastIndex(email, "@")+1:]
	if !strings.Contains(domain, ".") {
		return errBadEmail
	}
	return nil
}

func (s *Service) Create(ctx context.Context, n NewUser) (store.User, error) {
	email := store.NormalizeEmail(n.Email)
	if err := validEmail(email); err != nil {
		return store.User{}, err
	}
	set := s.DefaultSettings(strings.TrimSpace(n.FirstName), strings.TrimSpace(n.LastName))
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
	u, err := s.DB.Admin().CreateUser(ctx, email, set, s.Provision)
	if err != nil {
		return store.User{}, err
	}
	if hash != "" {
		if err := s.DB.For(u.ID).SetPasswordHash(ctx, hash); err != nil {
			return store.User{}, err
		}
	}
	slog.Info("users: user created", "user", u.ID)
	return u, nil
}

func (s *Service) SignUp(ctx context.Context, n NewUser) (store.User, error) {
	if n.Password == "" {
		return store.User{}, fmt.Errorf("a password is required")
	}
	if _, err := HashPassword(n.Password); err != nil {
		return store.User{}, err
	}
	return s.Create(ctx, n)
}

func (s *Service) DefaultSettings(firstName, lastName string) store.Settings {
	return store.Settings{FirstName: firstName, LastName: lastName, Timezone: s.defaultTimezone(), Locale: "en-US"}
}

func (s *Service) Provision(id string) error {
	if s.Memory == nil {
		return nil
	}
	return s.Memory.MkdirAll(MemoryDir(id))
}

func MemoryDir(userID string) string {
	return scope.UserScope{User: userID, Person: userID}.Dir()
}

func (s *Service) Update(ctx context.Context, userID string, version int64, set store.Settings) (store.User, error) {
	set.FirstName = strings.TrimSpace(set.FirstName)
	set.LastName = strings.TrimSpace(set.LastName)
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

func (s *Service) Delete(ctx context.Context, userID string) error {
	if err := s.DB.Admin().DeleteUser(ctx, userID); err != nil {
		return err
	}
	slog.Info("users: user deleted", "user", userID, "memory_kept", MemoryDir(userID))
	return nil
}

// Backend only until linking is verified (PWS-111): an unverified self-link would
// let anyone claim another person's account and its memory.
func (s *Service) Link(ctx context.Context, userID, connector, account string) (store.Integration, error) {
	in, err := s.DB.Admin().Link(ctx, userID, connector, account)
	if err != nil {
		return store.Integration{}, err
	}
	s.Adopt(userID, scope.UserScope{Connector: in.Connector, User: in.AccountID}.Dir())
	slog.Info("users: account linked", "user", userID, "connector", in.Connector, "account", in.AccountID)
	return in, nil
}

func (s *Service) Unlink(ctx context.Context, userID string, integrationID int64) error {
	if err := s.DB.Admin().Unlink(ctx, userID, integrationID); err != nil {
		return err
	}
	slog.Info("users: account unlinked", "user", userID, "integration", integrationID)
	return nil
}

func (s *Service) SetEmail(ctx context.Context, userID, email string) error {
	email = store.NormalizeEmail(email)
	if err := validEmail(email); err != nil {
		return err
	}
	if err := s.DB.For(userID).SetEmail(ctx, email); err != nil {
		return err
	}
	slog.Info("users: email changed", "user", userID)
	return nil
}

func (s *Service) SetPassword(ctx context.Context, userID, password string) error {
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	return s.DB.For(userID).SetPasswordHash(ctx, hash)
}

// A disabled user, an unknown email and a wrong password fail the same way.
func (s *Service) Authenticate(ctx context.Context, email, password string) (store.User, error) {
	u, hash, err := s.DB.Admin().Credentials(ctx, email)
	if err != nil || !CheckPassword(hash, password) || u.Status != store.StatusActive {
		return store.User{}, errBadLogin
	}
	return u, nil
}

var errBadLogin = errors.New("wrong email or password")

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
	if set.FirstName == "" || len(set.FirstName) > maxNameLen {
		return fmt.Errorf("first name must be 1-%d characters", maxNameLen)
	}
	if len(set.LastName) > maxNameLen {
		return fmt.Errorf("last name must be at most %d characters", maxNameLen)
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
