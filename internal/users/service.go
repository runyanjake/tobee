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

type Service struct {
	DB *store.DB

	Memory *sandboxfs.FS

	DefaultTimezone string
}

type NewUser struct {
	Login       string
	DisplayName string
	Password    string
}

var loginRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

func ValidLogin(login string) bool { return loginRe.MatchString(login) }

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

func (s *Service) SignUp(ctx context.Context, n NewUser) (store.User, error) {
	if n.Password == "" {
		return store.User{}, fmt.Errorf("a password is required")
	}
	if _, err := HashPassword(n.Password); err != nil {
		return store.User{}, err
	}
	return s.Create(ctx, n)
}

const (
	DefaultTurnsPerHour = 60
	MaxTurnsPerHour     = 1000
)

func (s *Service) DefaultSettings(displayName string) store.Settings {
	return store.Settings{DisplayName: displayName, Timezone: s.defaultTimezone(), Locale: "en-US", TurnsPerHour: DefaultTurnsPerHour}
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

func (s *Service) SetPassword(ctx context.Context, userID, password string) error {
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	return s.DB.For(userID).SetPasswordHash(ctx, hash)
}

// A disabled user, an unknown login and a wrong password fail the same way.
func (s *Service) Authenticate(ctx context.Context, login, password string) (store.User, error) {
	u, hash, err := s.DB.Admin().Credentials(ctx, login)
	if err != nil || !CheckPassword(hash, password) || u.Status != store.StatusActive {
		return store.User{}, errBadLogin
	}
	return u, nil
}

var errBadLogin = errors.New("wrong login or password")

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

type Unlinked struct {
	Folder string
	Files  int
}

// Folders under users/<connector>/<account>/ that no linked account maps to.
// Their owners are refused at admission until someone links the account.
func (s *Service) Unlinked(ctx context.Context) ([]Unlinked, error) {
	if s.Memory == nil {
		return nil, nil
	}
	links, err := s.DB.Admin().Integrations(ctx)
	if err != nil {
		return nil, err
	}
	linked := make(map[string]bool, len(links))
	for _, in := range links {
		linked[scope.UserScope{Connector: in.Connector, User: in.AccountID}.Dir()] = true
	}
	files, err := s.Memory.List("users")
	if err != nil {
		return nil, fmt.Errorf("users: list memory: %w", err)
	}
	counts := map[string]int{}
	var order []string
	for _, f := range files {
		parts := strings.SplitN(f, "/", 4)
		if len(parts) < 4 || strings.HasPrefix(parts[1], "u-") {
			continue
		}
		dir := strings.Join(parts[:3], "/")
		if linked[dir] {
			continue
		}
		if counts[dir] == 0 {
			order = append(order, dir)
		}
		counts[dir]++
	}
	out := make([]Unlinked, 0, len(order))
	for _, dir := range order {
		out = append(out, Unlinked{Folder: dir, Files: counts[dir]})
	}
	return out, nil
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
	if set.TurnsPerHour < 1 || set.TurnsPerHour > MaxTurnsPerHour {
		return fmt.Errorf("messages per hour must be 1-%d", MaxTurnsPerHour)
	}
	return nil
}

var localeRe = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
