package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	StatusActive   = "active"
	StatusDisabled = "disabled"
)

type Settings struct {
	FirstName string
	LastName  string
	Timezone  string
	Locale    string
}

func (s Settings) Name() string {
	return strings.TrimSpace(s.FirstName + " " + s.LastName)
}

type User struct {
	ID      string
	Email   string
	Version int64
	Settings
	Status          string
	Features        map[string]bool
	DiscordChannels []string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type DiscordChannel struct {
	ID        int64
	ChannelID string
	Label     string
	CreatedAt time.Time
}

type Integration struct {
	ID        int64
	UserID    string
	Connector string
	AccountID string
	CreatedAt time.Time
	// Zero when the backend made the link without verification.
	VerifiedAt time.Time
}

const userCols = `id, login, settings_version, first_name, last_name, status, timezone, locale, created_at, updated_at`

type rowScanner interface{ Scan(...any) error }

func scanUser(r rowScanner) (User, error) {
	var u User
	var created, updated int64
	err := r.Scan(&u.ID, &u.Email, &u.Version, &u.FirstName, &u.LastName, &u.Status,
		&u.Timezone, &u.Locale, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	u.CreatedAt, u.UpdatedAt = time.Unix(created, 0), time.Unix(updated, 0)
	return u, nil
}

func NormalizeAccount(connector, account string) (string, string) {
	return strings.ToLower(strings.TrimSpace(connector)), strings.ToLower(strings.TrimSpace(account))
}

func NormalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// Cross-user access for the backend only. Never hand it to tools or web handlers.
type Admin struct{ db *sql.DB }

// features seeds one user_features row per key; the users layer passes the
// registry defaults so this package needn't import it.
func (a *Admin) CreateUser(ctx context.Context, email string, s Settings, features map[string]bool, provision func(id string) error) (User, error) {
	id := NewUserID()
	t := now()
	err := runTx(ctx, a.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO users
			(id, login, first_name, last_name, display_name, status, timezone, locale, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, NormalizeEmail(email), s.FirstName, s.LastName, s.Name(), StatusActive, s.Timezone, s.Locale, t, t)
		if err != nil {
			return uniqueErr(err)
		}
		for key, on := range features {
			if _, err := tx.ExecContext(ctx, `INSERT INTO user_features (user_id, feature, enabled, updated_at) VALUES (?, ?, ?, ?)`,
				id, key, on, t); err != nil {
				return err
			}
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
	return (&Scoped{db: a.db, id: id}).Get(ctx)
}

func (a *Admin) UserByEmail(ctx context.Context, email string) (User, error) {
	return scanUser(a.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE login = ?`, NormalizeEmail(email)))
}

func (a *Admin) Credentials(ctx context.Context, email string) (User, string, error) {
	var hash string
	u, err := a.UserByEmail(ctx, email)
	if err != nil {
		return User{}, "", err
	}
	err = a.db.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, u.ID).Scan(&hash)
	return u, hash, err
}

func (a *Admin) DeleteUser(ctx context.Context, id string) error {
	res, err := a.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete user: %w", err)
	}
	return oneRow(res)
}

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

// The code is spent only when the link is made, so a refused link can be retried
// with the same code until it expires.
func (a *Admin) ConfirmLink(ctx context.Context, codeHash, connector, account string) (Integration, error) {
	connector, account = NormalizeAccount(connector, account)
	if connector == "" || account == "" {
		return Integration{}, fmt.Errorf("store: confirm link: connector and account are required")
	}
	in := Integration{Connector: connector, AccountID: account}
	err := runTx(ctx, a.db, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT c.user_id FROM link_codes c JOIN users u ON u.id = c.user_id
			WHERE c.code_hash = ? AND c.expires_at >= ? AND u.status = ?`, codeHash, now(), StatusActive).Scan(&in.UserID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		t := now()
		res, err := tx.ExecContext(ctx, `INSERT INTO user_integrations (user_id, connector, account_id, created_at, verified_at)
			VALUES (?, ?, ?, ?, ?)`, in.UserID, connector, account, t, t)
		if err != nil {
			return uniqueErr(err)
		}
		in.ID, _ = res.LastInsertId()
		in.CreatedAt, in.VerifiedAt = time.Unix(t, 0), time.Unix(t, 0)
		_, err = tx.ExecContext(ctx, `DELETE FROM link_codes WHERE code_hash = ?`, codeHash)
		return err
	})
	if err != nil {
		return Integration{}, fmt.Errorf("store: confirm link: %w", err)
	}
	return in, nil
}

func (a *Admin) DeleteLinkCode(ctx context.Context, codeHash string) error {
	if _, err := a.db.ExecContext(ctx, `DELETE FROM link_codes WHERE code_hash = ?`, codeHash); err != nil {
		return fmt.Errorf("store: delete link code: %w", err)
	}
	return nil
}

func (a *Admin) Unlink(ctx context.Context, userID string, integrationID int64) error {
	res, err := a.db.ExecContext(ctx, `DELETE FROM user_integrations WHERE id = ? AND user_id = ?`, integrationID, userID)
	if err != nil {
		return fmt.Errorf("store: unlink: %w", err)
	}
	return oneRow(res)
}

// A pending link code counts as linked: without it a first-time user could never
// reach the bot to link.
func (a *Admin) DiscordWanted(ctx context.Context) (bool, error) {
	var wanted bool
	err := a.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM users u JOIN user_features f ON f.user_id = u.id AND f.feature = 'discord' AND f.enabled = 1
		WHERE u.status = ? AND (
			EXISTS (SELECT 1 FROM user_integrations i WHERE i.user_id = u.id AND i.connector = 'discord')
			OR EXISTS (SELECT 1 FROM link_codes c WHERE c.user_id = u.id AND c.expires_at >= ?)))`,
		StatusActive, now()).Scan(&wanted)
	if err != nil {
		return false, fmt.Errorf("store: discord wanted: %w", err)
	}
	return wanted, nil
}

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

	_, _ = a.db.ExecContext(ctx, `DELETE FROM web_sessions WHERE expires_at < ?`, now())
	return nil
}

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

type Scoped struct {
	db *sql.DB
	id string
}

func (s *Scoped) ID() string { return s.id }

func (s *Scoped) Get(ctx context.Context) (User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, s.id))
	if err != nil {
		return User{}, err
	}
	if u.Features, err = s.features(ctx); err != nil {
		return User{}, err
	}
	chans, err := s.DiscordChannels(ctx)
	if err != nil {
		return User{}, err
	}
	for _, c := range chans {
		u.DiscordChannels = append(u.DiscordChannels, c.ChannelID)
	}
	return u, nil
}

func (s *Scoped) features(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT feature, enabled FROM user_features WHERE user_id = ?`, s.id)
	if err != nil {
		return nil, fmt.Errorf("store: features: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var key string
		var on bool
		if err := rows.Scan(&key, &on); err != nil {
			return nil, fmt.Errorf("store: features: %w", err)
		}
		out[key] = on
	}
	return out, rows.Err()
}

func (s *Scoped) SetFeature(ctx context.Context, key string, enabled bool) error {
	err := runTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := bumpVersion(ctx, tx, s.id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO user_features (user_id, feature, enabled, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (user_id, feature) DO UPDATE SET enabled = excluded.enabled, updated_at = excluded.updated_at`,
			s.id, key, enabled, now())
		return err
	})
	if err != nil {
		return fmt.Errorf("store: set feature: %w", err)
	}
	return nil
}

func (s *Scoped) DiscordChannels(ctx context.Context) ([]DiscordChannel, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, channel_id, label, created_at FROM user_discord_channels WHERE user_id = ? ORDER BY created_at, id`, s.id)
	if err != nil {
		return nil, fmt.Errorf("store: discord channels: %w", err)
	}
	defer rows.Close()
	var out []DiscordChannel
	for rows.Next() {
		var c DiscordChannel
		var created int64
		if err := rows.Scan(&c.ID, &c.ChannelID, &c.Label, &created); err != nil {
			return nil, fmt.Errorf("store: discord channels: %w", err)
		}
		c.CreatedAt = time.Unix(created, 0)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Scoped) AddDiscordChannel(ctx context.Context, channelID, label string) (DiscordChannel, error) {
	c := DiscordChannel{ChannelID: channelID, Label: label}
	err := runTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := bumpVersion(ctx, tx, s.id); err != nil {
			return err
		}
		t := now()
		res, err := tx.ExecContext(ctx, `INSERT INTO user_discord_channels (user_id, channel_id, label, created_at) VALUES (?, ?, ?, ?)`,
			s.id, channelID, label, t)
		if err != nil {
			return uniqueErr(err)
		}
		if c.ID, err = res.LastInsertId(); err != nil {
			return err
		}
		c.CreatedAt = time.Unix(t, 0)
		return nil
	})
	if err != nil {
		return DiscordChannel{}, fmt.Errorf("store: add discord channel: %w", err)
	}
	return c, nil
}

func (s *Scoped) RemoveDiscordChannel(ctx context.Context, id int64) error {
	err := runTx(ctx, s.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM user_discord_channels WHERE id = ? AND user_id = ?`, id, s.id)
		if err != nil {
			return err
		}
		if err := oneRow(res); err != nil {
			return err
		}
		return bumpVersion(ctx, tx, s.id)
	})
	if err != nil {
		return fmt.Errorf("store: remove discord channel: %w", err)
	}
	return nil
}

func (s *Scoped) Version(ctx context.Context) (int64, error) {
	var v int64
	err := s.db.QueryRowContext(ctx, `SELECT settings_version FROM users WHERE id = ?`, s.id).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return v, err
}

func (s *Scoped) UpdateSettings(ctx context.Context, expect int64, set Settings) (User, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET
		first_name = ?, last_name = ?, display_name = ?, timezone = ?, locale = ?,
		settings_version = settings_version + 1, updated_at = ?
		WHERE id = ? AND settings_version = ?`,
		set.FirstName, set.LastName, set.Name(), set.Timezone, set.Locale, now(), s.id, expect)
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

func (s *Scoped) SetEmail(ctx context.Context, email string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET login = ?, updated_at = ? WHERE id = ?`, NormalizeEmail(email), now(), s.id)
	if err != nil {
		return fmt.Errorf("store: set email: %w", uniqueErr(err))
	}
	return oneRow(res)
}

func (s *Scoped) SetPasswordHash(ctx context.Context, hash string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?`, hash, now(), s.id)
	if err != nil {
		return fmt.Errorf("store: set password: %w", err)
	}
	if err := oneRow(res); err != nil {
		return err
	}

	_, err = s.db.ExecContext(ctx, `DELETE FROM web_sessions WHERE user_id = ?`, s.id)
	return err
}

// A user holds at most one pending code; a new one replaces it.
func (s *Scoped) CreateLinkCode(ctx context.Context, codeHash string, expires time.Time) error {
	err := runTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM link_codes WHERE user_id = ? OR expires_at < ?`, s.id, now()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO link_codes (code_hash, user_id, expires_at) VALUES (?, ?, ?)`,
			codeHash, s.id, expires.Unix())
		return err
	})
	if err != nil {
		return fmt.Errorf("store: create link code: %w", err)
	}
	return nil
}

func (s *Scoped) PendingLinkCode(ctx context.Context) (time.Time, error) {
	var exp int64
	err := s.db.QueryRowContext(ctx, `SELECT expires_at FROM link_codes WHERE user_id = ? AND expires_at >= ?`,
		s.id, now()).Scan(&exp)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrNotFound
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("store: pending link code: %w", err)
	}
	return time.Unix(exp, 0), nil
}

func (s *Scoped) Integrations(ctx context.Context) ([]Integration, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, user_id, connector, account_id, created_at, COALESCE(verified_at, 0) FROM user_integrations WHERE user_id = ? ORDER BY connector, account_id`, s.id)
	if err != nil {
		return nil, fmt.Errorf("store: integrations: %w", err)
	}
	defer rows.Close()
	var out []Integration
	for rows.Next() {
		var in Integration
		var created, verified int64
		if err := rows.Scan(&in.ID, &in.UserID, &in.Connector, &in.AccountID, &created, &verified); err != nil {
			return nil, err
		}
		in.CreatedAt = time.Unix(created, 0)
		if verified != 0 {
			in.VerifiedAt = time.Unix(verified, 0)
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

func NewUserID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return "u-" + h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func now() int64 { return time.Now().Unix() }

// Every feature or channel write bumps the version so users.Directory reloads.
func bumpVersion(ctx context.Context, tx *sql.Tx, userID string) error {
	res, err := tx.ExecContext(ctx, `UPDATE users SET settings_version = settings_version + 1, updated_at = ? WHERE id = ?`, now(), userID)
	if err != nil {
		return err
	}
	return oneRow(res)
}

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
