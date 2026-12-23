package scheduler

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/internal/users"
	"github.com/runyanjake/tobee/server/internal/abilities"
)

func (m *JobManager) Reporter() abilities.Reporter { return jobsReporter{m: m} }

type jobsReporter struct{ m *JobManager }

func (r jobsReporter) Name() string { return "schedules" }

func (r jobsReporter) Render(ctx context.Context, since time.Time) (string, string) {
	sc, _ := scope.From(ctx)
	userID := sc.Person
	if !users.IsUserID(userID) {
		userID = ""
	}
	loc := r.m.Zone(ctx, userID)

	var done []firedJobEvent
	for _, ev := range r.m.snapshotRecent() {
		if ev.At.IsZero() || userID == "" || ev.UserID != userID {
			continue
		}
		if !since.IsZero() && ev.At.Before(since) {
			continue
		}
		done = append(done, ev)
	}
	jobs := r.m.ForUser(userID)
	sort.Slice(jobs, func(i, k int) bool { return jobs[i].CreatedAt.Before(jobs[k].CreatedAt) })

	var full strings.Builder
	full.WriteString("Doing: —\n")
	if len(done) == 0 {
		full.WriteString("Done: no jobs fired in window\n")
	} else {
		full.WriteString("Done:\n")
		for _, ev := range done {
			name := ev.Name
			if name == "" {
				name = ev.ID
			}
			suffix := ""
			if ev.OneShot {
				suffix = " (one-shot)"
			}
			fmt.Fprintf(&full, "  - %s at %s%s\n", name, FormatWhen(ev.At, loc), suffix)
		}
	}
	if len(jobs) == 0 {
		full.WriteString("Waiting: no jobs scheduled\n")
	} else {
		full.WriteString("Waiting:\n")
		for _, j := range jobs {
			label := j.Name
			if label == "" {
				label = jobSummaryLabel(j.Prompt)
			}
			if label == "" {
				label = j.ID
			}
			schedule := j.Cron
			if schedule == "" && !j.At.IsZero() {
				schedule = fmt.Sprintf("once at %s", FormatWhen(j.At, loc))
			}
			line := fmt.Sprintf("  - %s (%s) — %s", label, j.ID, schedule)
			if next := r.m.NextFire(j); !next.IsZero() {
				line += fmt.Sprintf(", next %s", FormatWhen(next, loc))
			}
			full.WriteString(line + "\n")
		}
	}

	summary := ""
	if len(done) > 0 {
		summary = fmt.Sprintf("%d reminder%s of yours went off", len(done), schedPlural(len(done)))
	}
	return full.String(), summary
}

const maxJobLabel = 72

func jobSummaryLabel(prompt string) string {
	s := strings.Join(strings.Fields(prompt), " ")
	if len(s) <= maxJobLabel {
		return s
	}
	return strings.TrimSpace(s[:maxJobLabel]) + "…"
}

func schedPlural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
