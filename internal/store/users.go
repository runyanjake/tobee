package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	StatusActive   = "active"
	StatusDisabled = "disabled"
)

// Settings are what a user edits about themselves. Every change bumps the
// user's settings version, which is how the running agent knows to reload.
type Settings struct {
	DisplayName string
	Timezone    string // IANA zone (D-055)
	Locale      string // BCP 47
}

// User is one row of users, without the password hash. Status and
// FeatureFlags are set from the backend only, never by the user (D-063).
type User struct {
	ID      string
	Login   string
	Version int64 // settings_version
	Settings
	Status       string
	FeatureFlags map[string]bool
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Integration is one connector account linked to a user (D-051).
type Integration struct {
	ID        int64
	UserID    string
	Connector string
	AccountID string
	CreatedAt time.Time
}

const userCols = `id, login, settings_version, display_name, status, timezone, locale, feature_flags, created_at, updated_at`

type rowScanner interface{ Scan(...any) error }

func scanUser(r rowScanner) (User, error) {
	var u User
	var flags string
	var created, updated int64
	err := r.Scan(&u.ID, &u.Login, &u.Version, &u.DisplayName, &u.Status,
		&u.Timezone, &u.Locale, &flags, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	if err := json.Unmarshal([]byte(flags), &u.FeatureFlags); err != nil {
		return User{}, fmt.Errorf("feature_flags of %s: %w", u.ID, err)
	}
	u.CreatedAt, u.UpdatedAt = time.Unix(created, 0), time.Unix(updated, 0)
	return u, nil
}

func flagsJSON(f map[string]bool) string {
	if len(f) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(f)
	return string(b)
}

// NormalizeAccount is how connector accounts are keyed: case and surrounding
// space never make two accounts out of one.
func NormalizeAccount(connector, account string) (string, string) {
	return strings.ToLower(strings.TrimSpace(connector)), strings.ToLower(strings.TrimSpace(account))
}

// --- Admin: cross-user operations ------------------------------------------

// Admin is the operator handle. Tools never receive it (D-052).
type Admin struct{ db *sql.DB }

// CreateUser inserts a user and runs provision with its new ID inside the
// same transaction: if provisioning fails, the row is rolled back (D-056).
func (a *Admin) CreateUser(ctx context.Context, login string, s Settings, provision func(id string) error) (User, error) {
	id := NewUserID()
	t := now()
	err := runTx(ctx, a.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO users
			(id, login, display_name, status, timezone, locale, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			id, strings.ToLower(login), s.DisplayName, StatusActive, s.Timezone, s.Locale, t, t)
		if err != nil {
			return uniqueErr(err)
		}
		if provision != nil {
			return provision(id)
		}
		return nil
	})
	if err != nil {
		return User{}, fmt.Errorf("store: create user: %w", err)
	}
	return a.User(ctx, id)
}

// Users lists every user, oldest first.
func (a *Admin) Users(ctx context.Context) ([]User, error) {
	rows, err := a.db.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY created_at, login`)
	if err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list users: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (a *Admin) User(ctx context.Context, id string) (User, error) {
	return scanUser(a.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id))
}

// UserByLogin returns the user with that login.
func (a *Admin) UserByLogin(ctx context.Context, login string) (User, error) {
	return scanUser(a.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE login = ?`, strings.ToLower(strings.TrimSpace(login))))
}

// Credentials returns the user and password hash for a login name.
func (a *Admin) Credentials(ctx context.Context, login string) (User, string, error) {
	var hash string
	u, err := scanUser(a.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE login = ?`, strings.ToLower(login)))
	if err != nil {
		return User{}, "", err
	}
	err = a.db.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, u.ID).Scan(&hash)
	return u, hash, err
}

// DeleteUser removes the user, their linked accounts and web logins.
func (a *Admin) DeleteUser(ctx context.Context, id string) error {
	res, err := a.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete user: %w", err)
	}
	return oneRow(res)
}

// Resolve returns the user a connector account is linked to.
func (a *Admin) Resolve(ctx context.Context, connector, account string) (string, error) {
	connector, account = NormalizeAccount(connector, account)
	var id string
	err := a.db.QueryRowContext(ctx,
		`SELECT user_id FROM user_integrations WHERE connector = ? AND account_id = ?`, connector, account).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// Link attaches a connector account to a user. An account already linked to
// anyone is refused with ErrConflict.
func (a *Admin) Link(ctx context.Context, userID, connector, account string) (Integration, error) {
	connector, account = NormalizeAccount(connector, account)
	if connector == "" || account == "" {
		return Integration{}, fmt.Errorf("store: link: connector and account are required")
	}
	t := now()
	res, err := a.db.ExecContext(ctx,
		`INSERT INTO user_integrations (user_id, connector, account_id, created_at) VALUES (?, ?, ?, ?)`,
		userID, connector, account, t)
	if err != nil {
		return Integration{}, fmt.Errorf("store: link: %w", uniqueErr(err))
	}
	id, _ := res.LastInsertId()
	return Integration{ID: id, UserID: userID, Connector: connector, AccountID: account, CreatedAt: time.Unix(t, 0)}, nil
}

// Unlink removes one linked account of one user.
func (a *Admin) Unlink(ctx context.Context, userID string, integrationID int64) error {
	res, err := a.db.ExecContext(ctx, `DELETE FROM user_integrations WHERE id = ? AND user_id = ?`, integrationID, userID)
	if err != nil {
		return fmt.Errorf("store: unlink: %w", err)
	}
	return oneRow(res)
}

// --- Web logins --------------------------------------------------------------

// WebSession is a signed-in browser. The token itself is never stored.
type WebSession struct {
	UserID  string
	CSRF    string
	Expires time.Time
}

func (a *Admin) CreateWebSession(ctx context.Context, tokenHash string, s WebSession) error {
	_, err := a.db.ExecContext(ctx, `INSERT INTO web_sessions (token_hash, user_id, csrf, expires_at) VALUES (?, ?, ?, ?)`,
		tokenHash, s.UserID, s.CSRF, s.Expires.Unix())
	if err != nil {
		return fmt.Errorf("store: create web session: %w", err)
	}
	// Expired rows are swept on sign-in: that is when they accumulate.
	_, _ = a.db.ExecContext(ctx, `DELETE FROM web_sessions WHERE expires_at < ?`, now())
	return nil
}

// WebSession returns an unexpired session by token hash.
func (a *Admin) WebSession(ctx context.Context, tokenHash string) (WebSession, error) {
	var s WebSession
	var exp int64
	err := a.db.QueryRowContext(ctx, `SELECT user_id, csrf, expires_at FROM web_sessions WHERE token_hash = ? AND expires_at >= ?`,
		tokenHash, now()).Scan(&s.UserID, &s.CSRF, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return WebSession{}, ErrNotFound
	}
	s.Expires = time.Unix(exp, 0)
	return s, err
}

func (a *Admin) DeleteWebSession(ctx context.Context, tokenHash string) error {
	_, err := a.db.ExecContext(ctx, `DELETE FROM web_sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// --- Scoped: one user's own rows ---------------------------------------------

// Scoped is bound to one user ID; every query it runs filters on it (D-052).
type Scoped struct {
	db *sql.DB
	id string
}

func (s *Scoped) ID() string { return s.id }

func (s *Scoped) Get(ctx context.Context) (User, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, s.id))
}

// Version is the light check run on every input: one indexed integer read.
func (s *Scoped) Version(ctx context.Context) (int64, error) {
	var v int64
	err := s.db.QueryRowContext(ctx, `SELECT settings_version FROM users WHERE id = ?`, s.id).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return v, err
}

// UpdateSettings writes settings if they are still at version expect, and
// bumps the version. A concurrent edit makes it fail with ErrStale instead of
// silently overwriting the other change.
func (s *Scoped) UpdateSettings(ctx context.Context, expect int64, set Settings) (User, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET
		display_name = ?, timezone = ?, locale = ?,
		settings_version = settings_version + 1, updated_at = ?
		WHERE id = ? AND settings_version = ?`,
		set.DisplayName, set.Timezone, set.Locale, now(), s.id, expect)
	if err != nil {
		return User{}, fmt.Errorf("store: update settings: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.Version(ctx); err != nil {
			return User{}, err
		}
		return User{}, ErrStale
	}
	return s.Get(ctx)
}

// SetStatus enables or disables the user, from the backend. It bumps the
// settings version so the agent sees it on the user's next message.
func (s *Scoped) SetStatus(ctx context.Context, status string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET status = ?,
		settings_version = settings_version + 1, updated_at = ? WHERE id = ?`, status, now(), s.id)
	if err != nil {
		return fmt.Errorf("store: set status: %w", err)
	}
	if err := oneRow(res); err != nil {
		return err
	}
	if status != StatusActive {
		_, err = s.db.ExecContext(ctx, `DELETE FROM web_sessions WHERE user_id = ?`, s.id)
	}
	return err
}

func (s *Scoped) SetPasswordHash(ctx context.Context, hash string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?`, hash, now(), s.id)
	if err != nil {
		return fmt.Errorf("store: set password: %w", err)
	}
	if err := oneRow(res); err != nil {
		return err
	}
	// A new password signs every browser out.
	_, err = s.db.ExecContext(ctx, `DELETE FROM web_sessions WHERE user_id = ?`, s.id)
	return err
}

func (s *Scoped) Integrations(ctx context.Context) ([]Integration, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, user_id, connector, account_id, created_at FROM user_integrations WHERE user_id = ? ORDER BY connector, account_id`, s.id)
	if err != nil {
		return nil, fmt.Errorf("store: integrations: %w", err)
	}
	defer rows.Close()
	var out []Integration
	for rows.Next() {
		var in Integration
		var created int64
		if err := rows.Scan(&in.ID, &in.UserID, &in.Connector, &in.AccountID, &created); err != nil {
			return nil, err
		}
		in.CreatedAt = time.Unix(created, 0)
		out = append(out, in)
	}
	return out, rows.Err()
}

// --- helpers -----------------------------------------------------------------

// NewUserID returns a fresh "u-<uuid>" (version 4) (D-051).
func NewUserID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return "u-" + h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func now() int64 { return time.Now().Unix() }

func oneRow(res sql.Result) error {
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func uniqueErr(err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return ErrConflict
	}
	return err
}
