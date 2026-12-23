// Package store is tobee's SQLite database: users, their linked connector
// accounts, and web logins (D-052). Per-user rows are reached only through a
// handle bound to one user (For), which adds the user filter itself; work that
// spans users goes through Admin, which tools never receive.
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

	_ "modernc.org/sqlite" // pure Go: the Alpine image needs no cgo
)

var (
	// ErrNotFound: no row for that key.
	ErrNotFound = errors.New("not found")
	// ErrConflict: a unique value (a login, a linked account) is taken.
	ErrConflict = errors.New("already in use")
	// ErrStale: the settings changed since the caller read them.
	ErrStale = errors.New("settings changed since they were read")
)

// DB is the open database. It is safe for concurrent use.
type DB struct {
	sql *sql.DB
}

// Open opens (creating if needed) the database at path and applies every
// pending migration, each in its own transaction (D-059).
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

// Ping reports whether the database is open and its schema readable.
func (d *DB) Ping(ctx context.Context) error {
	var v int
	return d.sql.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v)
}

// Admin is the operator handle: user CRUD, account linking, logins.
func (d *DB) Admin() *Admin { return &Admin{db: d.sql} }

// For returns the handle for one user's own rows.
func (d *DB) For(userID string) *Scoped { return &Scoped{db: d.sql, id: userID} }

// migrations are append-only: an applied one is never edited (D-059).
// users.role is no longer read or written (D-063); it stays until a later
// release drops it, so a service still on an older build keeps working.
var migrations = []string{
	// 1: users, linked accounts, web logins.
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
}

// migrateWithRetry retries a migration that found the file busy. Opening a
// connection switches a new file to WAL, and SQLite answers a second process
// doing the same at that moment with SQLITE_BUSY without calling the busy
// handler, so busy_timeout alone doesn't cover two services booting at once.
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

// migrate applies pending migrations. The agent and the web app open the
// same file and may boot together, so everything runs in one BEGIN IMMEDIATE
// transaction on one connection: it takes the write lock before reading the
// schema version, so a second process waits for it (busy_timeout) and then
// finds the work done. A deferred transaction would read first and fail with
// SQLITE_BUSY on upgrading to a write, which SQLite never retries.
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

func (d *DB) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	return runTx(ctx, d.sql, fn)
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
