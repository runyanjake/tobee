package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/telemetry"
	"github.com/runyanjake/tobee/server/internal/delivery"
	"github.com/runyanjake/tobee/server/internal/llm"
	"github.com/runyanjake/tobee/server/internal/mcphost"
	"github.com/runyanjake/tobee/server/internal/mcpserver"
	"github.com/runyanjake/tobee/server/internal/taskqueue"
)

const (
	replyTool = "reply"
	planTool  = "plan"
)

const (
	invalidNudge = "Your last response could not be read as a tool call. Call exactly one tool."
	budgetNudge  = "You cannot make more tool calls on this turn. Reply now with what you have, and say what wasn't done."
	verbatimNote = "That output is already shown to the user with your reply. Don't repeat it, " +
		"and don't ask for it again — answer what was actually asked."

	repeatNote = "Same arguments as earlier in this turn, so that was not run again. " +
		"If this answers the question, reply now. If you need different information, " +
		"call it with different arguments or call another tool."
	closedNote = "Same arguments again. %s is closed for the rest of this turn: " +
		"call a different tool or reply with what you have."
)

const (
	// Refusing a repeated call is not enough: a low-temperature model makes the
	// same choice again, so the tool closes after this many.
	maxSuppressed = 2

	maxStaleCalls = 3

	replyReserve = 15 * time.Second
)

type Loop struct {
	model  llm.Model
	tools  *mcphost.Host
	states *StateTemplates
	out    *delivery.Router

	maxBytes int
}

func NewLoop(model llm.Model, host *mcphost.Host, states *StateTemplates, out *delivery.Router, window llm.Window) *Loop {
	return &Loop{model: model, tools: host, states: states, out: out, maxBytes: window.PromptBytes()}
}

func (l *Loop) Name() string { return "react" }

func (l *Loop) Handle(t *Turn) {
	ctx, conv := t.Ctx, t.Conversation

	for _, m := range t.Request() {
		conv.Append(m)
	}
	if r := t.Task.Resume; r != nil && r.Pending != nil {
		l.resolveApproval(ctx, t, r.Pending)
	}
	directive, err := l.states.RenderPhase("turn", StateData{Kind: string(t.Event.Kind)})
	if err != nil {
		telemetry.Logger(ctx).Error("agent: turn directive failed", "err", err)
		return
	}
	conv.AppendHarness(llm.Message{Role: llm.RoleUser, Content: directive})
	t.React(reactPlanning)

	invalid, failures := 0, 0
	seen := map[string]string{}
	st := newRepeatState()
	reserve := replyReserve
	if dl, ok := ctx.Deadline(); ok {
		if quarter := time.Until(dl) / 4; quarter < reserve {
			reserve = quarter
		}
	}
	for step := 1; ; step++ {
		if stop := l.stalled(ctx, conv, st, reserve); stop.reason != "" {
			telemetry.Log(ctx, slog.LevelWarn, telemetry.Action, "agent: "+stop.event,
				"steps", t.Steps, "stale", st.stale, "closed", len(st.closed),
				"distinct_results", len(st.results), "conversation_bytes", conv.Bytes(),
				"reason", stop.reason)
			t.AddProblem("stalled", "", stop.reason)
			t.PromoteProblems()
			break
		}
		t.Steps = step
		sctx := telemetry.With(ctx, "step", step)
		d, err := decide(sctx, l.model, conv, l.offer(st.closed))
		switch {
		case errors.Is(err, llm.ErrInvalidDecision):
			if invalid++; invalid > 1 {
				t.AddProblem("unreadable", "", "I couldn't put together a usable tool call, twice over, so I stopped")
				return
			}
			t.AddRecovered("unreadable", "", "I couldn't put together a usable tool call and tried the step again")
			conv.AppendHarness(llm.Message{Role: llm.RoleUser, Content: invalidNudge})
			continue
		case err != nil:
			if failures++; failures > 1 || ctx.Err() != nil {
				t.AddProblem("model_error", "", "I couldn't finish thinking this through: "+firstLine(err.Error()))
				return
			}
			t.AddRecovered("model_error", "", "I hit an error thinking and tried again: "+firstLine(err.Error()))
			continue
		}

		call := d.Call
		conv.Append(llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}})
		switch call.Function.Name {
		case replyTool:
			conv.Unrecord()
			l.reply(sctx, t, call)
			return
		case planTool:
			l.plan(sctx, t, call)
		default:
			if len(t.Reactions) < 3 {
				t.React(reactExecuting)
			}
			if l.tools.NeedsApproval(call.Function.Name) {
				l.askApproval(sctx, t, call)
				return
			}
			l.use(sctx, t, call, seen, st)
			if t.Await != nil {
				return
			}
		}
	}

	conv.AppendHarness(llm.Message{Role: llm.RoleUser, Content: budgetNudge})
	d, err := decide(ctx, l.model, conv, []llm.ToolSpec{replySpec()})
	if err == nil {
		l.reply(ctx, t, d.Call)
		return
	}
	t.AddProblem("model_error", "", "I couldn't put my reply together")

	t.Reply = strings.TrimSpace(renderReply(replyArgs{}, t.Verbatim, t.Actions, t.Problems))
}

func (l *Loop) offer(closed map[string]bool) []llm.ToolSpec {
	catalog := l.tools.Tools()
	if len(closed) > 0 {
		open := make([]llm.ToolSpec, 0, len(catalog))
		for _, t := range catalog {
			if !closed[t.Name] {
				open = append(open, t)
			}
		}
		catalog = open
	}
	return append(catalog, replySpec(), llm.ToolSpec{
		Name: planTool,
		Description: "Only for work with several distinct steps: set the checklist the user sees. " +
			"Call again with updated statuses as steps finish. Never for a single lookup or a chat reply.",
		InputSchema: planSchema,
		Category:    llm.CategoryFinish,
	})
}

type repeatState struct {
	suppressed map[string]int
	closed     map[string]bool
	results    map[string]bool
	stale      int
}

func newRepeatState() *repeatState {
	return &repeatState{suppressed: map[string]int{}, closed: map[string]bool{}, results: map[string]bool{}}
}

func (s *repeatState) sawResult(content string) bool {
	if s.results[content] {
		s.stale++
		return false
	}
	s.results[content] = true
	s.stale = 0
	return true
}

type stop struct {
	event  string
	reason string
}

func (l *Loop) stalled(ctx context.Context, conv *Conversation, st *repeatState, reserve time.Duration) stop {
	switch {
	case st.stale >= maxStaleCalls:
		return stop{"turn stalled", fmt.Sprintf(
			"I made %d calls in a row that told me nothing new, so I stopped digging", st.stale)}
	case conv.Bytes() > l.maxBytes:
		return stop{"turn too large", "this turn got too large to keep working on, so it may be unfinished"}
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < reserve {
		return stop{"turn out of time", "I ran out of time before finishing, so this may be unfinished"}
	}
	return stop{}
}

func replySpec() llm.ToolSpec {
	return llm.ToolSpec{
		Name: replyTool,
		Description: "Answer the user and end the turn. Use it as soon as you can answer; " +
			"greetings and small talk need no other tool.",
		InputSchema: replySchema,
		Category:    llm.CategoryFinish,
	}
}

func (l *Loop) reply(ctx context.Context, t *Turn, call llm.ToolCall) {
	var args replyArgs
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
		telemetry.Logger(ctx).Error("agent: reply decode failed", "err", err)
		return
	}
	t.Reply = strings.TrimSpace(renderReply(args, t.Verbatim, t.Actions, t.Problems))
}

func (l *Loop) plan(ctx context.Context, t *Turn, call llm.ToolCall) {
	var p Plan
	ack := "ok"
	if err := json.Unmarshal([]byte(call.Function.Arguments), &p); err != nil {
		ack = fmt.Sprintf("error: %v", err)
	} else {
		t.Plan = &p
		titles := make([]string, len(p.Items))
		for i, it := range p.Items {
			titles[i] = it.Status + ": " + it.Title
		}
		telemetry.Log(ctx, slog.LevelInfo, telemetry.Thinking, "agent: plan", "goal", p.Goal, "steps", titles)
		l.showPlan(ctx, t)
	}
	t.Conversation.Append(llm.Message{Role: llm.RoleTool, ToolCallID: call.ID, Name: call.Function.Name, Content: ack})
}

func (l *Loop) showPlan(ctx context.Context, t *Turn) {
	origin := t.Event.Origin
	if len(t.Plan.Items) < minShownItems || !l.out.CanEdit(origin.Connector) {
		return
	}
	msg := t.Plan.Render()
	if t.PlanMessageID != "" {
		if err := l.out.Edit(ctx, origin, t.PlanMessageID, msg); err != nil {
			telemetry.Logger(ctx).Debug("agent: plan edit failed; continuing", "err", err)
		}
		return
	}
	telemetry.Log(ctx, slog.LevelInfo, telemetry.Output, "agent: output",
		"kind", "plan", "connector", origin.Connector, "channel", origin.Channel, telemetry.Content("content", msg))
	id, err := l.out.Send(ctx, origin, msg)
	if err != nil {
		telemetry.Logger(ctx).Warn("agent: plan send failed; continuing without it", "err", err)
		return
	}
	t.PlanMessageID = id
}

func (l *Loop) use(ctx context.Context, t *Turn, call llm.ToolCall, seen map[string]string, st *repeatState) {
	name := call.Function.Name
	key := name + "\x00" + canonicalJSON(call.Function.Arguments)
	if prev, ok := seen[key]; ok {
		note := repeatNote
		st.suppressed[name]++
		detail := fmt.Sprintf("I called %s twice the same way, so the second one didn't run", name)
		if st.suppressed[name] >= maxSuppressed {
			st.closed[name] = true
			note = fmt.Sprintf(closedNote, name)
			detail = fmt.Sprintf("I kept calling %s the same way (%d times), so I stopped using it",
				name, st.suppressed[name]+1)
		}
		st.stale++
		telemetry.Log(ctx, slog.LevelWarn, telemetry.Action, "agent: tool call repeated; not run",
			"tool", name, "call_id", call.ID, "suppressed", st.suppressed[name], "stale", st.stale,
			telemetry.Content("args", call.Function.Arguments))
		if st.closed[name] {
			telemetry.Log(ctx, slog.LevelWarn, telemetry.Action, "agent: tool closed",
				"tool", name, "suppressed", st.suppressed[name], "for", "the rest of this turn")
		}

		t.AddRecovered("repeated", name, detail)
		t.Conversation.Append(llm.Message{Role: llm.RoleTool, ToolCallID: call.ID, Name: name, Content: prev})
		t.Conversation.AppendHarness(llm.Message{Role: llm.RoleUser, Content: note})
		return
	}

	telemetry.Log(ctx, slog.LevelInfo, telemetry.Action, "agent: tool call",
		"tool", name, "call_id", call.ID, telemetry.Content("args", call.Function.Arguments))
	start := time.Now()
	res, err := l.tools.Call(ctx, name, json.RawMessage(call.Function.Arguments))
	content, note := res.Text, ""
	var rendered []string

	sig := res.Text
	status, level := "ok", slog.LevelInfo
	switch {
	case err != nil:
		content = fmt.Sprintf("error: %v", err)
		sig = content
		status, level = "failed", slog.LevelWarn
		t.AddProblem("tool_error", name, fmt.Sprintf("I tried %s and it failed: %s", name, firstLine(err.Error())))
	case res.IsError:
		content = "error: " + res.Text
		sig = content
		status, level = "error", slog.LevelWarn
		t.AddProblem("tool_error", name, fmt.Sprintf("I tried %s and it failed: %s", name, firstLine(res.Text)))
	case res.Await != nil:
		status = "await"
		t.Await = res.Await
	case res.Verbatim:
		t.AddVerbatim(name, res.Text)
		status = "verbatim"
		note = verbatimNote

		rendered = l.tools.VerbatimTools()
		for _, v := range rendered {
			st.closed[v] = true
		}
	}
	fresh := st.sawResult(sig)
	telemetry.Log(ctx, level, telemetry.Action, "agent: tool result",
		"tool", name, "call_id", call.ID, "status", status, "fresh", fresh,
		"duration_ms", time.Since(start).Milliseconds(), telemetry.Content("content", res.Text))
	if len(rendered) > 0 {
		telemetry.Log(ctx, slog.LevelInfo, telemetry.Action, "agent: tool closed",
			"tool", name, "reason", "it rendered the answer", "tools", rendered)
	}

	// Harness notes go in their own message so they are never saved to the session
	// or a transcript.
	t.Conversation.Append(llm.Message{Role: llm.RoleTool, ToolCallID: call.ID, Name: name, Content: content})
	if note != "" {
		t.Conversation.AppendHarness(llm.Message{Role: llm.RoleUser, Content: note})
	}

	cat := l.tools.Category(name)
	if cat == llm.CategoryRead {
		seen[key] = content
		return
	}

	clear(seen)
	clear(st.suppressed)
	if status != "await" {
		t.Actions = append(t.Actions, Action{Tool: name, OK: status == "ok" || status == "verbatim", Result: firstLine(content)})
	}
}

// Code writes the question, so the model can't soften or misstate what will run.
func (l *Loop) askApproval(ctx context.Context, t *Turn, call llm.ToolCall) {
	question := fmt.Sprintf("Confirm: %s %s\nReply yes to go ahead; anything else cancels.",
		call.Function.Name, compactJSON(call.Function.Arguments))
	telemetry.Log(ctx, slog.LevelInfo, telemetry.Action, "agent: approval requested",
		"tool", call.Function.Name, "call_id", call.ID, telemetry.Content("args", call.Function.Arguments))

	origin := t.Event.Origin
	keys := []string{event.ActorKey(origin, t.Event.Actor.ID)}
	if p := t.Event.Actor.Person; p != "" {
		keys = append(keys, event.PersonKey(p))
	}
	if msgID, err := l.out.Send(ctx, origin, question); err != nil {
		telemetry.Logger(ctx).Error("agent: approval question not sent; call dropped", "err", err)
		t.Conversation.Append(llm.Message{Role: llm.RoleTool, ToolCallID: call.ID, Name: call.Function.Name,
			Content: "error: could not ask the user for approval; nothing was run"})
		return
	} else if msgID != "" {
		keys = append([]string{event.ReplyKey(origin, msgID)}, keys...)
	}
	t.Conversation.Append(llm.Message{Role: llm.RoleTool, ToolCallID: call.ID, Name: call.Function.Name,
		Content: "Waiting for the user to approve. Nothing has run yet."})
	t.Await = &mcpserver.Await{Question: question, Keys: keys}
	t.Pending = &taskqueue.PendingCall{ID: call.ID, Tool: call.Function.Name, Arguments: call.Function.Arguments}
}

func (l *Loop) resolveApproval(ctx context.Context, t *Turn, p *taskqueue.PendingCall) {
	call := llm.ToolCall{ID: p.ID, Type: "function", Function: llm.FunctionCall{Name: p.Tool, Arguments: p.Arguments}}
	t.Conversation.Append(llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}})
	if !approved(t.Event.Content) {
		telemetry.Log(ctx, slog.LevelInfo, telemetry.Action, "agent: approval declined", "tool", p.Tool)
		t.Conversation.Append(llm.Message{Role: llm.RoleTool, ToolCallID: p.ID, Name: p.Tool,
			Content: "Not run: the user did not approve."})
		t.Actions = append(t.Actions, Action{Tool: p.Tool, OK: false, Result: "not run: not approved"})
		t.AddProblem("declined", p.Tool, fmt.Sprintf("I didn't run %s because you didn't approve it", p.Tool))
		return
	}
	telemetry.Log(ctx, slog.LevelInfo, telemetry.Action, "agent: approval granted", "tool", p.Tool)
	l.use(ctx, t, call, map[string]string{}, newRepeatState())
}

func approved(answer string) bool {
	a := strings.ToLower(strings.TrimSpace(answer))
	a = strings.TrimRight(a, ".!")
	switch a {
	case "yes", "y", "yeah", "yep", "yup", "ok", "okay", "sure", "confirm", "confirmed",
		"approve", "approved", "do it", "go ahead", "yes please", "please do":
		return true
	}
	return false
}

func canonicalJSON(raw string) string {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return raw
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func compactJSON(raw string) string {
	c := canonicalJSON(raw)
	if len(c) > 500 {
		c = c[:500] + "…"
	}
	return c
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
