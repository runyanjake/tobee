package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	jobCols   = `id, user_id, name, cron, at, timezone, prompt, connector, channel, thread, account, account_name, created_at`
	jobInsert = `INTO jobs (` + jobCols + `) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
)

type Job struct {
	ID       string
	UserID   string
	Name     string
	Cron     string
	At       time.Time
	Timezone string
	Prompt   string
	// Connector, Channel, Thread and Account are where the reminder was set,
	// kept only so a fire can reply there and ping the account; ownership is UserID.
	Connector   string
	Channel     string
	Thread      string
	Account     string
	AccountName string
	CreatedAt   time.Time
}

func (j Job) IsRecurring() bool { return j.Cron != "" }

func (s *Scoped) Jobs(ctx context.Context) ([]Job, error) {
	out, err := queryJobs(ctx, s.db, `SELECT `+jobCols+` FROM jobs WHERE user_id = ? ORDER BY created_at, id`, s.id)
	if err != nil {
		return nil, fmt.Errorf("store: jobs: %w", err)
	}
	return out, nil
}

// The upsert only replaces a row this user owns, so a job id can never be taken
// over by another user; that case reports ErrNotFound.
func (s *Scoped) SaveJob(ctx context.Context, j Job) error {
	if j.ID == "" {
		return fmt.Errorf("store: save job: id required")
	}
	j.UserID = s.id
	res, err := s.db.ExecContext(ctx, `INSERT `+jobInsert+`
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name, cron = excluded.cron, at = excluded.at, timezone = excluded.timezone,
			prompt = excluded.prompt, connector = excluded.connector, channel = excluded.channel,
			thread = excluded.thread, account = excluded.account, account_name = excluded.account_name
		WHERE jobs.user_id = excluded.user_id`, jobArgs(j)...)
	if err != nil {
		return fmt.Errorf("store: save job: %w", err)
	}
	return oneRow(res)
}

func (s *Scoped) DeleteJob(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM jobs WHERE id = ? AND user_id = ?`, id, s.id); err != nil {
		return fmt.Errorf("store: delete job: %w", err)
	}
	return nil
}

func (a *Admin) Jobs(ctx context.Context) ([]Job, error) {
	out, err := queryJobs(ctx, a.db, `SELECT `+jobCols+` FROM jobs ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("store: all jobs: %w", err)
	}
	return out, nil
}

// All or nothing; a job whose id is already present is left as it is, so an
// interrupted import can be run again.
func (a *Admin) ImportJobs(ctx context.Context, jobs []Job) (int, error) {
	added := 0
	err := runTx(ctx, a.db, func(tx *sql.Tx) error {
		for _, j := range jobs {
			if j.ID == "" || j.UserID == "" {
				return fmt.Errorf("job %q: id and user required", j.ID)
			}
			res, err := tx.ExecContext(ctx, `INSERT OR IGNORE `+jobInsert, jobArgs(j)...)
			if err != nil {
				return fmt.Errorf("job %s: %w", j.ID, err)
			}
			if n, _ := res.RowsAffected(); n > 0 {
				added++
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("store: import jobs: %w", err)
	}
	return added, nil
}

func queryJobs(ctx context.Context, db *sql.DB, query string, args ...any) ([]Job, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// A zero time is stored as 0 so a recurring job has no "at".
func scanJob(r rowScanner) (Job, error) {
	var j Job
	var at, created int64
	err := r.Scan(&j.ID, &j.UserID, &j.Name, &j.Cron, &at, &j.Timezone, &j.Prompt,
		&j.Connector, &j.Channel, &j.Thread, &j.Account, &j.AccountName, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, err
	}
	if at != 0 {
		j.At = time.Unix(at, 0)
	}
	j.CreatedAt = time.Unix(created, 0)
	return j, nil
}

func jobArgs(j Job) []any {
	var at int64
	if !j.At.IsZero() {
		at = j.At.Unix()
	}
	return []any{j.ID, j.UserID, j.Name, j.Cron, at, j.Timezone, j.Prompt,
		j.Connector, j.Channel, j.Thread, j.Account, j.AccountName, j.CreatedAt.Unix()}
}
