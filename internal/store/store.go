package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("not found")

	ErrConflict = errors.New("already in use")

	ErrStale = errors.New("settings changed since they were read")
)

type DB struct {
	sql *sql.DB
}

func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("store: mkdir: %w", err)
	}
	dsn := "file:" + path +
		"?_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	d := &DB{sql: db}
	if err := d.migrateWithRetry(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return d, nil
}

func (d *DB) Close() error { return d.sql.Close() }

func (d *DB) Ping(ctx context.Context) error {
	var v int
	return d.sql.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v)
}

func (d *DB) Admin() *Admin { return &Admin{db: d.sql} }

func (d *DB) For(userID string) *Scoped { return &Scoped{db: d.sql, id: userID} }

// Append-only: never edit an applied migration. users.role is unused and
// users.display_name is written but not read; both stay until a later release so
// an older build of either service keeps working. users.login holds the sign-in
// email. user_integrations.verified_at is NULL for a link the backend made.
// users.feature_flags is unread since migration 5 moved features to user_features.
var migrations = []string{
	`CREATE TABLE users (
		id               TEXT PRIMARY KEY,
		login            TEXT NOT NULL UNIQUE,
		display_name     TEXT NOT NULL,
		role             TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('owner', 'member')),
		status           TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
		timezone         TEXT NOT NULL,
		locale           TEXT NOT NULL DEFAULT 'en-US',
		feature_flags    TEXT NOT NULL DEFAULT '{}',
		password_hash    TEXT NOT NULL DEFAULT '',
		settings_version INTEGER NOT NULL DEFAULT 1,
		created_at       INTEGER NOT NULL,
		updated_at       INTEGER NOT NULL
	);
	CREATE TABLE user_integrations (
		id         INTEGER PRIMARY KEY,
		user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		connector  TEXT NOT NULL,
		account_id TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		UNIQUE (connector, account_id)
	);
	CREATE INDEX user_integrations_user ON user_integrations(user_id);
	CREATE TABLE web_sessions (
		token_hash TEXT PRIMARY KEY,
		user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		csrf       TEXT NOT NULL,
		expires_at INTEGER NOT NULL
	);`,
	`ALTER TABLE users ADD COLUMN first_name TEXT NOT NULL DEFAULT '';
	ALTER TABLE users ADD COLUMN last_name TEXT NOT NULL DEFAULT '';
	UPDATE users SET first_name = display_name;`,
	`CREATE TABLE jobs (
		id           TEXT PRIMARY KEY,
		user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name         TEXT NOT NULL DEFAULT '',
		cron         TEXT NOT NULL DEFAULT '',
		at           INTEGER NOT NULL DEFAULT 0,
		timezone     TEXT NOT NULL DEFAULT '',
		prompt       TEXT NOT NULL,
		connector    TEXT NOT NULL,
		channel      TEXT NOT NULL,
		thread       TEXT NOT NULL DEFAULT '',
		account      TEXT NOT NULL DEFAULT '',
		account_name TEXT NOT NULL DEFAULT '',
		created_at   INTEGER NOT NULL
	);
	CREATE INDEX jobs_user ON jobs(user_id);`,
	`ALTER TABLE user_integrations ADD COLUMN verified_at INTEGER;
	CREATE TABLE link_codes (
		code_hash  TEXT PRIMARY KEY,
		user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		expires_at INTEGER NOT NULL
	);
	CREATE INDEX link_codes_user ON link_codes(user_id);`,
	`CREATE TABLE user_features (
		user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		feature    TEXT NOT NULL,
		enabled    INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (user_id, feature)
	);
	INSERT INTO user_features (user_id, feature, enabled, updated_at) SELECT id, 'discord', 1, CAST(strftime('%s','now') AS INTEGER) FROM users;
	INSERT INTO user_features (user_id, feature, enabled, updated_at) SELECT id, 'email',   0, CAST(strftime('%s','now') AS INTEGER) FROM users;
	CREATE TABLE user_discord_channels (
		id         INTEGER PRIMARY KEY,
		user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		channel_id TEXT NOT NULL,
		label      TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		UNIQUE (user_id, channel_id)
	);
	CREATE INDEX user_discord_channels_channel ON user_discord_channels(channel_id);`,
}

// SQLite returns SQLITE_BUSY without calling the busy handler when two processes
// switch a new file to WAL at once, so busy_timeout alone doesn't cover both
// services booting together.
func (d *DB) migrateWithRetry(ctx context.Context) error {
	deadline := time.Now().Add(15 * time.Second)
	wait := 10 * time.Millisecond
	for {
		err := d.migrate(ctx)
		if err == nil || !isBusy(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(wait)
		wait = min(wait*2, 500*time.Millisecond)
	}
}

func isBusy(err error) bool {
	return err != nil && strings.Contains(err.Error(), "SQLITE_BUSY")
}

// BEGIN IMMEDIATE takes the write lock before the schema version is read. A
// deferred transaction would fail upgrading from read to write, which SQLite never
// retries.
func (d *DB) migrate(ctx context.Context) error {
	conn, err := d.sql.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("store: migrate: lock: %w", err)
	}
	if err := applyPending(ctx, conn); err != nil {
		conn.ExecContext(context.Background(), `ROLLBACK`)
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		conn.ExecContext(context.Background(), `ROLLBACK`)
		return fmt.Errorf("store: migrate: commit: %w", err)
	}
	return nil
}

func applyPending(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("store: migrations table: %w", err)
	}
	var applied int
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&applied); err != nil {
		return fmt.Errorf("store: read schema version: %w", err)
	}
	for v := applied + 1; v <= len(migrations); v++ {
		if _, err := conn.ExecContext(ctx, migrations[v-1]); err != nil {
			return fmt.Errorf("store: migration %d: %w", v, err)
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, v, now()); err != nil {
			return fmt.Errorf("store: migration %d: %w", v, err)
		}
	}
	return nil
}

func runTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}
