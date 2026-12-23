package agent

import (
	"context"
	"strings"

	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/telemetry"
	"github.com/runyanjake/tobee/server/internal/delivery"
	"github.com/runyanjake/tobee/server/internal/llm"
	"github.com/runyanjake/tobee/server/internal/mcpserver"
	"github.com/runyanjake/tobee/server/internal/taskqueue"
)

type Turn struct {
	Ctx          context.Context
	Task         *taskqueue.Task
	Event        event.Event
	Conversation *Conversation

	Plan          *Plan
	PlanMessageID string

	Reply string

	Await   *mcpserver.Await
	Pending *taskqueue.PendingCall

	Actions []Action

	Problems []Problem

	Steps int

	Verbatim []VerbatimBlock

	Reactions []string

	out *delivery.Router
}

type Action struct {
	Tool   string
	OK     bool
	Result string
}

type VerbatimBlock struct {
	Tool string
	Body string
}

type Problem struct {
	Kind      string
	Tool      string
	Detail    string
	Recovered bool
}

func (t *Turn) AddProblem(kind, tool, detail string) { t.problem(kind, tool, detail, false) }

func (t *Turn) AddRecovered(kind, tool, detail string) { t.problem(kind, tool, detail, true) }

func (t *Turn) PromoteProblems() {
	for i := range t.Problems {
		t.Problems[i].Recovered = false
	}
}

func (t *Turn) problem(kind, tool, detail string, recovered bool) {
	for i, p := range t.Problems {
		if p.Kind == kind && p.Tool == tool {
			t.Problems[i].Detail = detail
			t.Problems[i].Recovered = p.Recovered && recovered
			return
		}
	}
	t.Problems = append(t.Problems, Problem{Kind: kind, Tool: tool, Detail: detail, Recovered: recovered})
}

func (t *Turn) AddVerbatim(tool, body string) {
	body = strings.TrimSpace(body)
	if body == "" {
		return
	}
	for _, v := range t.Verbatim {
		if v.Body == body {
			return
		}
	}
	t.Verbatim = append(t.Verbatim, VerbatimBlock{Tool: tool, Body: body})
}

func (t *Turn) Request() []llm.Message {
	if r := t.Task.Resume; r != nil {
		return []llm.Message{
			{Role: llm.RoleUser, Content: r.Request},
			{Role: llm.RoleAssistant, Content: r.Question},
			{Role: llm.RoleUser, Content: t.Event.Content},
		}
	}
	return []llm.Message{{Role: llm.RoleUser, Content: t.Event.Content}}
}

func (t *Turn) React(emoji string) {
	if t.Event.MessageID == "" || t.out == nil {
		return
	}
	if err := t.out.React(t.Ctx, t.Event.Origin, t.Event.MessageID, emoji, true); err != nil {
		telemetry.Logger(t.Ctx).Debug("agent: react failed; continuing", "err", err, "emoji", emoji)
		return
	}
	t.Reactions = append(t.Reactions, emoji)
}

func (t *Turn) clearReactions() {
	if t.Event.MessageID == "" || t.out == nil {
		return
	}
	for _, emoji := range t.Reactions {
		if err := t.out.React(t.Ctx, t.Event.Origin, t.Event.MessageID, emoji, false); err != nil {
			telemetry.Logger(t.Ctx).Debug("agent: reaction removal failed; continuing", "err", err, "emoji", emoji)
		}
	}
	t.Reactions = nil
}
