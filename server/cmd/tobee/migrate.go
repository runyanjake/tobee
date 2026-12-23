package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/server/internal/scheduler"
)

const migrateUsage = `usage: tobee migrate [-dry-run] [-orphans=fail|skip]

Imports reminders still saved as data/scheduler/jobs/*.json into the database,
attributing each to the user its account is linked to. -dry-run prints the plan
and every job it can't attribute. Unattributed jobs fail the run unless
-orphans=skip leaves them behind. Every file is moved, never deleted, into
data/legacy/<timestamp>/scheduler/jobs/.`

func migrateCommand(args []string, stdout io.Writer) int {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, migrateUsage) }
	dryRun := fs.Bool("dry-run", false, "print the plan without changing anything")
	orphans := fs.String("orphans", "fail", "fail or skip jobs that can't be attributed to a user")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *orphans != "fail" && *orphans != "skip" {
		fmt.Fprintln(os.Stderr, migrateUsage)
		return 2
	}
	setupTimezone()
	dataDir := envOr("DATA_DIR", "data")
	db, err := store.Open(dbPath(dataDir))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer db.Close()

	var plan io.Writer
	if *dryRun {
		plan = stdout
	}
	err = importLegacyJobs(context.Background(), db, legacyImport{DataDir: dataDir, SkipOrphans: *orphans == "skip", DryRun: plan})
	if err != nil {
		fmt.Fprintln(os.Stderr, "tobee migrate:", err)
		return 1
	}
	return 0
}

type legacyImport struct {
	DataDir     string
	SkipOrphans bool
	// A nil DryRun runs the import; otherwise the plan is printed there and
	// nothing changes.
	DryRun io.Writer
}

func importLegacyJobs(ctx context.Context, db *store.DB, opts legacyImport) error {
	now := time.Now()
	plan, err := scheduler.PlanLegacy(ctx, db, filepath.Join(opts.DataDir, "scheduler", "jobs"), now)
	if err != nil {
		return err
	}
	if opts.DryRun != nil {
		fmt.Fprintln(opts.DryRun, plan.String())
		return nil
	}
	if plan.Empty() {
		return nil
	}
	legacy := filepath.Join(opts.DataDir, "legacy", now.UTC().Format("20060102T150405Z"), "scheduler", "jobs")
	added, err := scheduler.ApplyLegacy(ctx, db, plan, scheduler.LegacyApply{MoveTo: legacy, SkipOrphans: opts.SkipOrphans})
	if err != nil {
		return fmt.Errorf("%w\n%s", err, plan)
	}
	slog.Info("jobs: legacy imported", "imported", added, "expired", len(plan.Expired),
		"skipped", len(plan.Orphans), "moved_to", legacy)
	return nil
}
