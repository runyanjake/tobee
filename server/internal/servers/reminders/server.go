package reminders

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/internal/users"
	"github.com/runyanjake/tobee/server/internal/mcpserver"
	"github.com/runyanjake/tobee/server/internal/scheduler"
)

const (
	pendingURI      = "schedule://pending"
	pendingPriority = 0.4
	pendingMax      = 10
)

func New(instructions string, m *scheduler.JobManager) *mcpserver.Server {
	srv := mcpserver.New("reminders", instructions)

	srv.AddResource(mcpserver.Resource{
		URI:         pendingURI,
		Name:        "pending",
		Description: "The reminders and jobs this user has waiting.",
		MIMEType:    "text/markdown",
		Pinned:      true,
		PinPriority: pendingPriority,
		Read:        readPending(m),
	})
	srv.Add(mcpserver.Tool{
		Name: "create",
		Description: `Schedule a future prompt to yourself. Exactly one of "at" or "cron" must be set.

- at:   RFC3339 timestamp ("2026-06-26T18:30:00-07:00") OR relative ("in 10m", "in 2h30m") for a one-shot.
        A clock time the user names ("4:40pm") is in their time zone: build it from the now and tz stamped in <context>,
        and prefer an absolute timestamp over a duration you worked out in your head. A timestamp without an offset is read in the user's time zone.
- cron: standard 5-field cron expression ("0 9 * * MON-FRI") OR robfig descriptor ("@every 30m", "@hourly", "@daily"), read in the user's time zone.

When the time arrives the "prompt" text comes back to you as a new message on the same channel, prefixed with "[reminder due: <name>]" — at that point you say it to the user, you don't describe the schedule. Use this for reminders, follow-ups, and periodic checks. Returns the job id — keep it if you may want to change or cancel it.

Only for something new. To move, reword or reschedule a reminder that already exists, call reminders_update with its id: a second create leaves both to fire.`,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"prompt": {"type": "string", "description": "The note that comes back to you when the time arrives. For a reminder, write what the user needs to hear (\"leave for basketball with Damian\"); for a task, write the directive (\"check the deploy status and report back\"). Not a confirmation — you are writing to your future self, not to the user."},
				"at":     {"type": "string", "description": "RFC3339 absolute time (without an offset it is the user's time zone) or \"in <duration>\". Mutually exclusive with cron."},
				"cron":   {"type": "string", "description": "Cron expression for recurring fires. Mutually exclusive with at."},
				"name":   {"type": "string", "description": "Optional short label used in logs and the fire marker."}
			},
			"required": ["prompt"]
		}`),
		Handler: createHandler(m),
	})

	srv.Add(mcpserver.Tool{
		Name: "update",
		Description: `Change a reminder that already exists, keeping its id. This is what to call when the user moves, rewords or reschedules something they already asked for — not reminders_create, which would leave the original to fire as well.

Only the fields you pass change; the rest stay as they are. "at" and "cron" replace one another, so setting one clears the other.`,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"id":     {"type": "string", "description": "Job id, from reminders_create or reminders_list"},
				"at":     {"type": "string", "description": "New fire time: RFC3339 absolute time or \"in <duration>\". Clears cron."},
				"cron":   {"type": "string", "description": "New cron expression. Clears at."},
				"prompt": {"type": "string", "description": "New note to come back to you when it fires. Rewrite this when the old text no longer says what the user needs to hear."},
				"name":   {"type": "string", "description": "New short label."}
			},
			"required": ["id"]
		}`),
		Handler: updateHandler(m),
	})

	srv.Add(mcpserver.Tool{
		Name:        "cancel",
		Description: `Cancel a scheduled job by id. Cancelling an unknown or already-fired id is not an error.`,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"id": {"type": "string", "description": "Job id returned by reminders_create"}
			},
			"required": ["id"]
		}`),
		Handler: cancelHandler(m),
	})

	srv.Add(mcpserver.Tool{
		Name: "list",
		Description: `The reminders and recurring jobs set right now, as "<id>  <when>  <name>  <prompt>" rows. ` +
			`This is what to call whenever the user asks what reminders or schedules they have.`,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {}
		}`),
		ReadOnly: true,
		Handler:  listHandler(m),
	})
	return srv
}

func createHandler(m *scheduler.JobManager) mcpserver.Handler {
	return func(ctx context.Context, args json.RawMessage) (string, error) {
		var in struct {
			Prompt string `json:"prompt"`
			At     string `json:"at"`
			Cron   string `json:"cron"`
			Name   string `json:"name"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", fmt.Errorf("invalid args: %w", err)
		}
		s, userID, err := owner(ctx)
		if err != nil {
			return "", err
		}
		if s.Connector == "" || s.Channel == "" {
			return "", fmt.Errorf(`reminders_create unavailable: no originating channel attached to this turn`)
		}
		loc := m.Zone(ctx, userID)

		j := scheduler.Job{
			UserID:      userID,
			Name:        strings.TrimSpace(in.Name),
			Prompt:      in.Prompt,
			Cron:        strings.TrimSpace(in.Cron),
			Connector:   s.Connector,
			Channel:     s.Channel,
			Thread:      s.Thread,
			Account:     s.User,
			AccountName: s.UserName,
		}
		if strings.TrimSpace(in.At) != "" {
			t, err := parseAt(in.At, loc)
			if err != nil {
				return "", err
			}
			j.At = t
		}

		if clash, ok := duplicatePending(m.ForUser(userID), j.Prompt); ok {
			return "", fmt.Errorf("%s already covers that (%s, %q). Change that one with reminders_update, or cancel it first — a second reminder would fire as well",
				clash.ID, describeWhen(clash, loc), clash.Prompt)
		}

		created, err := m.Create(ctx, j)
		if err != nil {
			return "", err
		}

		if created.IsRecurring() {
			return fmt.Sprintf("scheduled %s (cron %s)", created.ID, created.Cron), nil
		}
		return fmt.Sprintf("scheduled %s (fires %s, %s)", created.ID,
			scheduler.FormatWhen(created.At, loc), created.At.In(loc).Format(time.RFC3339)), nil
	}
}

func updateHandler(m *scheduler.JobManager) mcpserver.Handler {
	return func(ctx context.Context, args json.RawMessage) (string, error) {
		// Pointers tell "not passed" from empty, so moving a time doesn't blank
		// the prompt.
		var in struct {
			ID     string  `json:"id"`
			At     *string `json:"at"`
			Cron   *string `json:"cron"`
			Prompt *string `json:"prompt"`
			Name   *string `json:"name"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", fmt.Errorf("invalid args: %w", err)
		}
		id := strings.TrimSpace(in.ID)
		if id == "" {
			return "", fmt.Errorf("id is required (reminders_list gives the ids)")
		}
		hasAt := in.At != nil && strings.TrimSpace(*in.At) != ""
		hasCron := in.Cron != nil && strings.TrimSpace(*in.Cron) != ""
		if hasAt && hasCron {
			return "", fmt.Errorf(`pass "at" or "cron", not both: a reminder is either one-shot or recurring`)
		}

		_, userID, err := owner(ctx)
		if err != nil {
			return "", err
		}
		loc := m.Zone(ctx, userID)

		var p scheduler.JobPatch
		if hasAt {
			t, err := parseAt(*in.At, loc)
			if err != nil {
				return "", err
			}
			p.At = &t
		}
		if hasCron {
			p.Cron = in.Cron
		}
		if in.Prompt != nil {
			p.Prompt = in.Prompt
		}
		if in.Name != nil {
			p.Name = in.Name
		}
		if p.At == nil && p.Cron == nil && p.Prompt == nil && p.Name == nil {
			return "", fmt.Errorf("nothing to change: pass at, cron, prompt or name")
		}

		updated, err := m.Update(ctx, userID, id, p)
		if err != nil {
			return "", err
		}
		if updated.IsRecurring() {
			return fmt.Sprintf("updated %s (cron %s)", updated.ID, updated.Cron), nil
		}
		return fmt.Sprintf("updated %s (now fires %s, %s)", updated.ID,
			scheduler.FormatWhen(updated.At, loc), updated.At.In(loc).Format(time.RFC3339)), nil
	}
}

const minDuplicatePrompt = 10

func duplicatePending(pending []scheduler.Job, prompt string) (scheduler.Job, bool) {
	want := normalizePrompt(prompt)
	if len(want) < minDuplicatePrompt {
		return scheduler.Job{}, false
	}
	for _, j := range pending {
		got := normalizePrompt(j.Prompt)
		if len(got) < minDuplicatePrompt {
			continue
		}
		if got == want || strings.Contains(got, want) || strings.Contains(want, got) {
			return j, true
		}
	}
	return scheduler.Job{}, false
}

func normalizePrompt(s string) string {
	var b strings.Builder
	gap := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if gap && b.Len() > 0 {
				b.WriteByte(' ')
			}
			gap = false
			b.WriteRune(r)
			continue
		}
		gap = true
	}
	return b.String()
}

func cancelHandler(m *scheduler.JobManager) mcpserver.Handler {
	return func(ctx context.Context, args json.RawMessage) (string, error) {
		var in struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return "", fmt.Errorf("invalid args: %w", err)
		}
		if in.ID == "" {
			return "", fmt.Errorf("id is required")
		}
		_, userID, err := owner(ctx)
		if err != nil {
			return "", err
		}
		if err := m.Cancel(ctx, userID, in.ID); err != nil {
			return "", err
		}
		return "cancelled " + in.ID, nil
	}
}

func listHandler(m *scheduler.JobManager) mcpserver.Handler {
	return func(ctx context.Context, _ json.RawMessage) (string, error) {
		_, userID, err := owner(ctx)
		if err != nil {
			return "", err
		}
		jobs := m.ForUser(userID)
		if len(jobs) == 0 {
			return "(no scheduled jobs)", nil
		}
		loc := m.Zone(ctx, userID)
		var sb strings.Builder
		for _, j := range jobs {
			when := describeWhen(j, loc)
			label := j.Name
			if label == "" {
				label = "-"
			}
			fmt.Fprintf(&sb, "%s  %s  %s  %s\n", j.ID, when, label, j.Prompt)
		}
		return strings.TrimRight(sb.String(), "\n"), nil
	}
}

func owner(ctx context.Context) (scope.UserScope, string, error) {
	s, ok := scope.From(ctx)
	if !ok || !users.IsUserID(s.Person) {
		return s, "", fmt.Errorf("reminders unavailable: this account isn't linked to a tobee user")
	}
	return s, s.Person, nil
}

func describeWhen(j scheduler.Job, loc *time.Location) string {
	if j.IsRecurring() {
		return j.Cron
	}
	return scheduler.FormatWhen(j.At, loc)
}

var localLayouts = []string{"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02 15:04"}

func parseAt(s string, loc *time.Location) (time.Time, error) {
	s = strings.TrimSpace(s)
	if rest, ok := strings.CutPrefix(s, "in "); ok {
		d, err := time.ParseDuration(strings.TrimSpace(rest))
		if err != nil {
			return time.Time{}, fmt.Errorf("invalid duration %q: %w", rest, err)
		}
		return time.Now().Add(d), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	for _, layout := range localLayouts {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid time %q (expected RFC3339 or \"in <duration>\")", s)
}

func readPending(m *scheduler.JobManager) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		_, userID, err := owner(ctx)
		if err != nil {
			return "", nil
		}
		jobs := m.ForUser(userID)
		if len(jobs) == 0 {
			return "", nil
		}
		loc := m.Zone(ctx, userID)
		var b strings.Builder
		b.WriteString("<reminders>\nWaiting to fire. When one does, it arrives as a message to you.\n")
		for i, j := range jobs {
			if i == pendingMax {
				fmt.Fprintf(&b, "…and %d more\n", len(jobs)-pendingMax)
				break
			}
			when := describeWhen(j, loc)
			name := j.Name
			if name == "" {
				name = j.ID
			}
			fmt.Fprintf(&b, "- %s (%s): %s\n", name, when, oneLine(j.Prompt))
		}
		b.WriteString("</reminders>")
		return b.String(), nil
	}
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return s
}
