package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/runyanjake/tobee/internal/store"
)

// "integration" is the connector name in job files saved before the rename.
type legacyJob struct {
	ID        string    `json:"id"`
	Name      string    `json:"name,omitempty"`
	Cron      string    `json:"cron,omitempty"`
	At        time.Time `json:"at,omitempty"`
	Prompt    string    `json:"prompt"`
	Connector string    `json:"integration"`
	Channel   string    `json:"channel"`
	Thread    string    `json:"thread,omitempty"`
	User      string    `json:"user,omitempty"`
	UserName  string    `json:"userName,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

type LegacyOrphan struct {
	File   string
	Reason string
}

type LegacyPlan struct {
	Dir     string
	Import  []Job
	Expired []string
	Orphans []LegacyOrphan
	files   []string
}

type LegacyApply struct {
	MoveTo      string
	SkipOrphans bool
}

var ErrLegacyOrphans = errors.New("some legacy jobs can't be attributed to a user")

func (p LegacyPlan) Empty() bool { return len(p.files) == 0 }

func PlanLegacy(ctx context.Context, db *store.DB, dir string, now time.Time) (LegacyPlan, error) {
	plan := LegacyPlan{Dir: dir}
	matches, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return plan, fmt.Errorf("jobs: legacy: %w", err)
	}
	sort.Strings(matches)
	admin := db.Admin()
	for _, path := range matches {
		name := filepath.Base(path)
		plan.files = append(plan.files, name)
		data, err := os.ReadFile(path)
		if err != nil {
			return plan, fmt.Errorf("jobs: legacy: %w", err)
		}
		var lj legacyJob
		if err := json.Unmarshal(data, &lj); err != nil {
			plan.Orphans = append(plan.Orphans, LegacyOrphan{name, "not valid JSON: " + err.Error()})
			continue
		}
		if lj.Cron == "" && !lj.At.IsZero() && lj.At.Before(now) {
			plan.Expired = append(plan.Expired, name)
			continue
		}
		if lj.ID == "" || lj.Connector == "" || lj.User == "" {
			plan.Orphans = append(plan.Orphans, LegacyOrphan{name, "no id, connector or account recorded"})
			continue
		}
		userID, err := admin.Resolve(ctx, lj.Connector, lj.User)
		if errors.Is(err, store.ErrNotFound) {
			plan.Orphans = append(plan.Orphans, LegacyOrphan{name, fmt.Sprintf("%s account %s is not linked to a user", lj.Connector, lj.User)})
			continue
		}
		if err != nil {
			return plan, fmt.Errorf("jobs: legacy: resolve %s: %w", name, err)
		}
		created := lj.CreatedAt
		if created.IsZero() {
			created = now
		}
		// These were set against the instance clock, so they keep firing in it.
		plan.Import = append(plan.Import, Job{
			ID: lj.ID, UserID: userID, Name: lj.Name, Cron: lj.Cron, At: lj.At,
			Timezone: time.Local.String(), Prompt: lj.Prompt,
			Connector: lj.Connector, Channel: lj.Channel, Thread: lj.Thread,
			Account: lj.User, AccountName: lj.UserName, CreatedAt: created,
		})
	}
	return plan, nil
}

func (p LegacyPlan) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "legacy jobs in %s: %d to import, %d expired, %d unattributed\n",
		p.Dir, len(p.Import), len(p.Expired), len(p.Orphans))
	for _, j := range p.Import {
		fmt.Fprintf(&b, "  import  %s  user %s  %s\n", j.ID, j.UserID, oneLineLabel(j))
	}
	for _, f := range p.Expired {
		fmt.Fprintf(&b, "  expired %s\n", f)
	}
	for _, o := range p.Orphans {
		fmt.Fprintf(&b, "  orphan  %s  %s\n", o.File, o.Reason)
	}
	return strings.TrimRight(b.String(), "\n")
}

// Fails on any orphan unless SkipOrphans is set; nothing is imported or moved
// then. Every file is moved, never deleted, into MoveTo.
func ApplyLegacy(ctx context.Context, db *store.DB, p LegacyPlan, opts LegacyApply) (int, error) {
	if p.Empty() {
		return 0, nil
	}
	if len(p.Orphans) > 0 && !opts.SkipOrphans {
		return 0, fmt.Errorf("jobs: %w (%d); run `tobee migrate -dry-run`, then `tobee migrate -orphans=skip` to leave them behind",
			ErrLegacyOrphans, len(p.Orphans))
	}
	added, err := db.Admin().ImportJobs(ctx, p.Import)
	if err != nil {
		return 0, fmt.Errorf("jobs: legacy import: %w", err)
	}
	if err := os.MkdirAll(opts.MoveTo, 0o755); err != nil {
		return added, fmt.Errorf("jobs: legacy: %w", err)
	}
	for _, name := range p.files {
		if err := os.Rename(filepath.Join(p.Dir, name), filepath.Join(opts.MoveTo, name)); err != nil {
			return added, fmt.Errorf("jobs: legacy: move %s: %w", name, err)
		}
	}
	_ = os.Remove(p.Dir)
	return added, nil
}

func oneLineLabel(j Job) string {
	if j.Name != "" {
		return j.Name
	}
	return jobSummaryLabel(j.Prompt)
}
