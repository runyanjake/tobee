package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/sandboxfs"
	"github.com/runyanjake/tobee/internal/telemetry"
	"github.com/runyanjake/tobee/server/internal/delivery"
	"github.com/runyanjake/tobee/server/internal/llm"
	"github.com/runyanjake/tobee/server/internal/mcphost"
	"github.com/runyanjake/tobee/server/internal/mcpserver"
	memoryserver "github.com/runyanjake/tobee/server/internal/servers/memory"
	userserver "github.com/runyanjake/tobee/server/internal/servers/user"
	"github.com/runyanjake/tobee/server/internal/session"
	"github.com/runyanjake/tobee/server/internal/taskqueue"
)

// scriptedLLM answers each Decide with the next scripted call and records what it was sent.
type scriptedLLM struct {
	mu       sync.Mutex
	calls    []call
	requests [][]llm.Message
	offered  [][]string // tool names offered per call
}

// call.invalid simulates output that could not be read as a tool call.
type call struct {
	name, args, reasoning string
	invalid               bool
}

func (s *scriptedLLM) Decide(_ context.Context, msgs []llm.Message, tools []llm.ToolSpec) (*llm.Decision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, append([]llm.Message(nil), msgs...))
	names := make([]string, len(tools))
	for i, t := range tools {
		names[i] = t.Name
	}
	s.offered = append(s.offered, names)
	if len(s.calls) == 0 {
		return nil, fmt.Errorf("script exhausted")
	}
	c := s.calls[0]
	s.calls = s.calls[1:]
	if c.invalid {
		return &llm.Decision{Raw: "some prose"}, fmt.Errorf("%w: prose", llm.ErrInvalidDecision)
	}
	offered := false
	for _, t := range tools {
		offered = offered || t.Name == c.name
	}
	if !offered {
		return nil, fmt.Errorf("scripted %s was not offered", c.name)
	}
	return &llm.Decision{
		Call: llm.ToolCall{
			ID: fmt.Sprintf("call-%d", len(s.requests)), Type: "function",
			Function: llm.FunctionCall{Name: c.name, Arguments: c.args},
		},
		Reasoning: c.reasoning,
	}, nil
}

func (s *scriptedLLM) script(calls ...call) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, calls...)
}

type chat struct {
	mu   sync.Mutex
	sent []string
}

func (c *chat) Send(_ context.Context, _ event.Address, text string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, text)
	return fmt.Sprintf("m%d", len(c.sent)), nil
}

type harness struct {
	sessions *session.Store
	archived [][]session.Exchange // what the sessions archived, oldest first
	out      *delivery.Router
	loop     *Loop
	llm      *scriptedLLM
	chat     *chat
	queue    *taskqueue.Queue
	rt       *Runtime
}

func newHarness(t *testing.T, extra ...*mcpserver.Server) *harness {
	t.Helper()
	fake := &scriptedLLM{}

	out := delivery.NewRouter()
	ch := &chat{}
	out.Register("chat", ch)

	host := mcphost.New()
	t.Cleanup(host.Close)
	for _, s := range append([]*mcpserver.Server{userserver.New("", out)}, extra...) {
		if err := host.ConnectInProcess(context.Background(), s); err != nil {
			t.Fatal(err)
		}
	}

	states, err := LoadStateTemplates(filepath.Join("..", "..", "prompts", "state"))
	if err != nil {
		t.Fatal(err)
	}
	loop := NewLoop(fake, host, states, out, llm.Window{ContextTokens: 64 * 1024, MaxTokens: 2048})
	q, err := taskqueue.Open(t.TempDir(), 10)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{llm: fake, chat: ch, queue: q, out: out, loop: loop}
	h.sessions, err = session.Open(t.TempDir(), session.Limits{Idle: time.Hour, History: 16 * 1024},
		func(_ *session.Session, part []session.Exchange) (string, error) {
			h.archived = append(h.archived, part)
			return "transcript.md", nil
		})
	if err != nil {
		t.Fatal(err)
	}
	h.rt = NewRuntime(q, &ContextBuilder{Host: host}, out, loop, Config{TurnBudget: 10 * time.Second}).WithSessions(h.sessions)
	return h
}

// closeSession archives jake's session and returns what it held.
func (h *harness) closeSession(t *testing.T) []session.Exchange {
	t.Helper()
	h.sessions.History("jake", time.Now().Add(2*time.Hour))
	if len(h.archived) == 0 {
		t.Fatal("nothing was archived")
	}
	return h.archived[len(h.archived)-1]
}

func (h *harness) runNext(t *testing.T, ev event.Event) *taskqueue.Task {
	t.Helper()
	if err := h.queue.Enqueue(ev); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	task, err := h.queue.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h.rt.run(context.Background(), task)
	return task
}

func chatEvent(id, content, inReplyTo string) event.Event {
	return event.Event{
		ID: id, Source: "chat", Kind: event.KindMessage,
		Actor:     event.Actor{ID: "u1", Name: "jake", Person: "jake"},
		Origin:    event.Address{Connector: "chat", Channel: "c1"},
		InReplyTo: inReplyTo, Content: content,
	}
}

// A clarifying question parks the task; the answer resumes it with the
// original request, the question, and the answer as ordinary chat (D-018).
func TestAskParksAndAnswerResumes(t *testing.T) {
	h := newHarness(t)

	h.llm.script(call{name: "user_ask", args: `{"question":"Which file?"}`})
	h.runNext(t, chatEvent("e1", "rename the file", ""))

	if len(h.chat.sent) != 1 || h.chat.sent[0] != "Which file?" {
		t.Fatalf("sent = %q, want only the question", h.chat.sent)
	}
	if _, parked := h.queue.Stats(); parked != 1 {
		t.Fatalf("parked = %d, want 1", parked)
	}

	h.llm.script(call{name: "reply", args: `{"spoken":"Renamed notes.md."}`})
	task := h.runNext(t, chatEvent("e2", "notes.md", "m1"))

	if task.Resume == nil {
		t.Fatal("answer did not resume the parked task")
	}
	if last := h.chat.sent[len(h.chat.sent)-1]; last != "Renamed notes.md." {
		t.Fatalf("reply = %q", last)
	}

	msgs := h.llm.requests[len(h.llm.requests)-1]
	var convo []string
	for _, m := range msgs[1:] { // skip system
		if strings.HasPrefix(m.Content, "<phase") {
			break
		}
		convo = append(convo, string(m.Role)+":"+m.Content)
	}
	want := []string{"user:rename the file", "assistant:Which file?", "user:notes.md"}
	if strings.Join(convo, "|") != strings.Join(want, "|") {
		t.Fatalf("resumed conversation = %q, want %q", convo, want)
	}
}

// A greeting is one model call and one message: no plan, no second reply.
func TestGreetingIsOneCallOneMessage(t *testing.T) {
	h := newHarness(t)
	h.llm.script(call{name: "reply", args: `{"spoken":"Hey!"}`})
	h.runNext(t, chatEvent("e1", "Hey @TOBEE", ""))

	if len(h.llm.requests) != 1 {
		t.Fatalf("model calls = %d, want 1", len(h.llm.requests))
	}
	if len(h.chat.sent) != 1 || h.chat.sent[0] != "Hey!" {
		t.Fatalf("sent = %q", h.chat.sent)
	}
}

// Verbatim tool output reaches the user even when the model's own words
// say something else (D-014); the lookup's reply needs no synthesis phase.
func TestVerbatimToolOutputIsDelivered(t *testing.T) {
	h := newHarness(t, statusServer())
	h.llm.script(
		call{name: "status_summary", args: `{}`},
		call{name: "reply", args: `{"spoken":"Here you go."}`},
	)
	h.runNext(t, chatEvent("e1", "how are things?", ""))

	if got := h.chat.sent; len(got) != 1 || got[0] != "Here you go.\n\nEverything quiet." {
		t.Fatalf("sent = %q", got)
	}
	// The tool result is what happened, and it is saved to the session; the
	// "already shown" note is harness text in its own message, so it never
	// reaches a transcript (D-042).
	msgs := h.llm.requests[1]
	result, note := msgs[len(msgs)-2], msgs[len(msgs)-1]
	if result.Role != llm.RoleTool || result.Content != "Everything quiet." {
		t.Fatalf("verbatim result = %+v, want the clean tool output", result)
	}
	if note.Role != llm.RoleUser || !strings.Contains(note.Content, "Don't repeat it") {
		t.Fatalf("note = %+v, want a separate harness message", note)
	}
	for _, m := range h.sessions.History("jake", time.Now()) {
		if strings.Contains(m.Content, "Don't repeat it") {
			t.Fatalf("a harness note was saved to the session: %q", m.Content)
		}
	}
}

// A verbatim tool renders the finished answer, so once one has run they all
// close: stacking a second report on the first is how a shopping-list request
// came back as a status dump (D-042).
func TestVerbatimToolClosesAfterRendering(t *testing.T) {
	h := newHarness(t, statusServer())
	h.llm.script(
		call{name: "status_summary", args: `{}`},
		call{name: "status_quiet", args: `{}`},
		call{name: "reply", args: `{"spoken":"Here you go."}`},
	)
	h.runNext(t, chatEvent("e1", "how are things?", ""))

	for i, offered := range h.llm.offered[1:] {
		for _, name := range offered {
			if name == "status_summary" {
				t.Fatalf("status_summary still offered on call %d: %v", i+2, offered)
			}
		}
	}
}

// A plan is shown only for several steps and only where it can be edited.
func TestPlanShownOnlyWhenMultiStepAndEditable(t *testing.T) {
	h := newHarness(t)
	ed := &editableChat{}
	h.out.Register("chat", ed)
	h.llm.script(
		call{name: "plan", args: `{"goal":"One thing.","steps":[{"title":"Do it","status":"active"}]}`},
		call{name: "plan", args: `{"goal":"Two things.","steps":[{"title":"A","status":"active"},{"title":"B","status":"pending"}]}`},
		call{name: "plan", args: `{"goal":"Two things.","steps":[{"title":"A","status":"done"},{"title":"B","status":"done"}]}`},
		call{name: "reply", args: `{"spoken":"Both done."}`},
	)
	h.runNext(t, chatEvent("e1", "do A then B", ""))

	if len(ed.sent) != 2 || !strings.Contains(ed.sent[0], "⏳ 2. B") || ed.sent[1] != "Both done." {
		t.Fatalf("sent = %q", ed.sent)
	}
	if len(ed.edits) != 1 || !strings.Contains(ed.edits[0], "✅ 2. B") {
		t.Fatalf("edits = %q", ed.edits)
	}
}

// A turn that stops learning anything is forced to reply rather than failing
// silently. There is no call cap: staleness is what ends it (D-039).
func TestStallForcesReply(t *testing.T) {
	h := newHarness(t, statusServer())
	// Four different calls, each returning the same thing: not repeats, but no
	// progress either, which is what a call cap could never tell apart.
	h.llm.script(
		call{name: "status_quiet", args: `{}`},
		call{name: "status_quiet", args: `{"window":"2h"}`},
		call{name: "status_quiet", args: `{"window":"3h"}`},
		call{name: "status_quiet", args: `{"window":"4h"}`},
		call{name: "reply", args: `{"spoken":"Partly done."}`},
	)
	h.runNext(t, chatEvent("e1", "loop forever", ""))

	last := h.llm.offered[len(h.llm.offered)-1]
	if len(last) != 1 || last[0] != "reply" {
		t.Fatalf("final call offered %v, want only reply", last)
	}
	if got := h.chat.sent; len(got) != 1 || !strings.HasPrefix(got[0], "Partly done.") {
		t.Fatalf("sent = %q", got)
	}
}

// Unreadable output is retried once with a nudge and never kept in the
// transcript, so later calls can't continue it (D-023).
func TestInvalidOutputIsNotKept(t *testing.T) {
	h := newHarness(t)
	h.llm.script(
		call{invalid: true},
		call{name: "reply", args: `{"spoken":"Hey."}`},
	)
	h.runNext(t, chatEvent("e1", "hey", ""))

	if got := h.chat.sent; len(got) != 1 || got[0] != "Hey." {
		t.Fatalf("sent = %q", got)
	}
	retry := h.llm.requests[1]
	for _, m := range retry {
		if strings.Contains(m.Content, "some prose") {
			t.Fatal("invalid output was kept in the conversation")
		}
	}
	if last := retry[len(retry)-1]; last.Content != invalidNudge {
		t.Fatalf("retry did not end with the nudge: %+v", last)
	}
}

// The reasoning chain is reconstructable from the log alone, all tagged
// with the task (D-022).
func TestTurnLogsTheReasoningChain(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(telemetry.NewHandler(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))))
	defer slog.SetDefault(prev)

	h := newHarness(t, statusServer())
	h.llm.script(
		call{name: "plan", args: `{"goal":"Report status.","steps":[{"title":"Check","status":"active"},{"title":"Report","status":"pending"}]}`,
			reasoning: "Two steps."},
		call{name: "status_summary", args: `{}`},
		call{name: "reply", args: `{"spoken":"Here you go."}`},
	)
	task := h.runNext(t, chatEvent("e1", "how are things?", ""))

	var chain []string
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("bad log line %q: %v", line, err)
		}
		cat, _ := rec["cat"].(string)
		if cat == "" {
			t.Fatalf("record without cat: %v", rec)
		}
		if cat == "system" || cat == "llm" {
			continue
		}
		if rec["task"] != task.ID {
			t.Fatalf("chain record without task id: %v", rec)
		}
		chain = append(chain, cat+" "+rec["msg"].(string))
	}
	// Each record carries both its category and its scannable tag (D-022, D-040).
	want := []string{
		"input [INPUT] agent: input",
		"thinking [REASONING] agent: reasoning",
		"thinking [PLAN] agent: plan",
		"action [TOOL_CALL] agent: tool call",
		"action [TOOL_RESULT] agent: tool result",
		// A verbatim tool rendered the answer, so the verbatim tools close (D-042).
		"action [TOOL_CLOSED] agent: tool closed",
		"output [OUTPUT] agent: output",
	}
	if strings.Join(chain, "\n") != strings.Join(want, "\n") {
		t.Fatalf("chain =\n%s\nwant\n%s", strings.Join(chain, "\n"), strings.Join(want, "\n"))
	}
}

func statusServer() *mcpserver.Server {
	s := mcpserver.New("status", "")
	s.Add(mcpserver.Tool{Name: "summary", Verbatim: true, ReadOnly: true, Handler: func(context.Context, json.RawMessage) (string, error) {
		return "Everything quiet.", nil
	}})
	// Two more ways to ask the same thing, neither verbatim, for testing a loop
	// that varies the tool rather than the arguments.
	for _, name := range []string{"quiet", "hush"} {
		s.Add(mcpserver.Tool{Name: name, ReadOnly: true, Handler: func(context.Context, json.RawMessage) (string, error) {
			return "Everything quiet.", nil
		}})
	}
	return s
}

// editableChat is a chat channel that supports edits, like Discord.
type editableChat struct {
	chat
	edits []string
}

func (c *editableChat) Edit(_ context.Context, _ event.Address, _, text string) error {
	c.edits = append(c.edits, text)
	return nil
}

func memoryServer(t *testing.T, files ...string) (*mcpserver.Server, *sandboxfs.FS) {
	t.Helper()
	fs, err := sandboxfs.NewFS(t.TempDir(), 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		_ = fs.Write("users/jake/"+f, "content of "+f)
	}
	return memoryserver.New("", fs), fs
}

// "Delete these" needs the previous message: a session carries it into the
// next turn, including what tools really returned (D-028).
func TestSessionCarriesTheConversation(t *testing.T) {
	h := newHarness(t)
	h.llm.script(call{name: "reply", args: `{"spoken":"You have a.md and b.md."}`})
	h.runNext(t, chatEvent("e1", "list my files", ""))

	h.llm.script(call{name: "reply", args: `{"spoken":"ok"}`})
	h.runNext(t, chatEvent("e2", "delete these", ""))

	var convo []string
	for _, m := range h.llm.requests[1][1:] {
		if strings.HasPrefix(m.Content, "<phase") {
			break
		}
		convo = append(convo, string(m.Role)+":"+m.Content)
	}
	want := []string{"user:list my files", "assistant:You have a.md and b.md.", "user:delete these"}
	if strings.Join(convo, "|") != strings.Join(want, "|") {
		t.Fatalf("conversation = %q, want %q", convo, want)
	}
}

// A session belongs to the person, not the connector: Discord then email
// is one conversation, and the reply goes where the new message came from.
func TestSessionFollowsThePersonAcrossConnectors(t *testing.T) {
	h := newHarness(t)
	mail := &chat{}
	h.out.Register("mail", mail)

	h.llm.script(call{name: "reply", args: `{"spoken":"Noted."}`})
	h.runNext(t, chatEvent("e1", "my dog is Biscuit", ""))

	ev := chatEvent("e2", "what is my dog called?", "")
	ev.Source, ev.Origin = "mail", event.Address{Connector: "mail", Channel: "jake@example.com"}
	ev.Actor.ID = "jake@example.com"
	h.llm.script(call{name: "reply", args: `{"spoken":"Biscuit."}`})
	h.runNext(t, ev)

	joined := ""
	for _, m := range h.llm.requests[1] {
		joined += m.Content + "\n"
	}
	if !strings.Contains(joined, "my dog is Biscuit") {
		t.Fatal("email turn did not see the Discord message")
	}
	if len(mail.sent) != 1 || mail.sent[0] != "Biscuit." {
		t.Fatalf("mail sent = %q", mail.sent)
	}
}

// A destructive call runs only after a plain yes, exactly as proposed, and
// the reply reports what really happened in a code-written line (D-029).
func TestDestructiveCallNeedsApproval(t *testing.T) {
	mem, fs := memoryServer(t, "a.md", "b.md")
	h := newHarness(t, mem)

	h.llm.script(call{name: "memory_delete", args: `{"uris":["memory://user/a.md"]}`})
	h.runNext(t, chatEvent("e1", "delete a.md", ""))

	if !fs.Exists("users/jake/a.md") {
		t.Fatal("deleted before approval")
	}
	if len(h.chat.sent) != 1 || !strings.HasPrefix(h.chat.sent[0], "Confirm: memory_delete") {
		t.Fatalf("sent = %q, want the code-written confirmation", h.chat.sent)
	}

	h.llm.script(call{name: "reply", args: `{"spoken":"Deleted a.md."}`})
	h.runNext(t, chatEvent("e2", "yes", "m1"))

	if fs.Exists("users/jake/a.md") || !fs.Exists("users/jake/b.md") {
		t.Fatal("approval did not delete exactly the proposed file")
	}
	if got := h.chat.sent[1]; !strings.Contains(got, "✅ memory_delete: deleted memory://user/a.md") {
		t.Fatalf("reply = %q, want the action line", got)
	}
}

func TestDeclinedCallDoesNotRun(t *testing.T) {
	mem, fs := memoryServer(t, "a.md")
	h := newHarness(t, mem)
	h.llm.script(call{name: "memory_delete", args: `{"uris":["memory://user/a.md"]}`})
	h.runNext(t, chatEvent("e1", "delete a.md", ""))

	// The model may still claim success; the code-written line says otherwise.
	h.llm.script(call{name: "reply", args: `{"spoken":"Done, it's gone."}`})
	h.runNext(t, chatEvent("e2", "actually no", "m1"))

	if !fs.Exists("users/jake/a.md") {
		t.Fatal("declined delete ran")
	}
	if got := h.chat.sent[1]; !strings.Contains(got, "❌ memory_delete: not run: not approved") {
		t.Fatalf("reply = %q", got)
	}
}

// An identical read in the same turn returns the earlier result instead of
// running again, until a write could have changed it.
func TestRepeatedReadIsNotRerun(t *testing.T) {
	mem, _ := memoryServer(t, "a.md")
	h := newHarness(t, mem)
	h.llm.script(
		call{name: "memory_list", args: `{}`},
		call{name: "memory_list", args: `{}`},
		call{name: "reply", args: `{"spoken":"a.md"}`},
	)
	h.runNext(t, chatEvent("e1", "list", ""))

	msgs := h.llm.requests[2]
	result, note := msgs[len(msgs)-2], msgs[len(msgs)-1]
	// The cached result is replayed as the tool result; the refusal is harness
	// text in its own message, so neither a transcript nor a later search sees
	// it (D-042).
	if result.Role != llm.RoleTool || strings.Contains(result.Content, "Same arguments") {
		t.Fatalf("cached result = %+v, want the clean earlier output", result)
	}
	if note.Role != llm.RoleUser || !strings.Contains(note.Content, "Same arguments as earlier") {
		t.Fatalf("repeat not caught: %+v", note)
	}
	// The refusal invites a different argument set rather than ending the tool.
	if !strings.Contains(note.Content, "different arguments") {
		t.Fatalf("refusal did not offer varying the arguments: %s", note.Content)
	}
}

// Writes show up under the reply whatever the model says about them.
func TestWriteIsReportedUnderTheReply(t *testing.T) {
	mem, _ := memoryServer(t)
	h := newHarness(t, mem)
	h.llm.script(
		call{name: "memory_write", args: `{"path":"INDEX.md","content":"- nothing yet"}`},
		call{name: "reply", args: `{"spoken":"Saved."}`},
	)
	h.runNext(t, chatEvent("e1", "start an index", ""))
	if got := h.chat.sent[0]; got != "Saved.\n\n✅ memory_write: wrote memory://user/INDEX.md (13 bytes)" {
		t.Fatalf("reply = %q", got)
	}
}

// A question asked on one connector can be answered on another: the
// person key matches when neither the reply nor the channel does (D-027).
func TestQuestionAnsweredFromAnotherConnector(t *testing.T) {
	h := newHarness(t)
	mail := &chat{}
	h.out.Register("mail", mail)
	h.llm.script(call{name: "user_ask", args: `{"question":"Which file?"}`})
	h.runNext(t, chatEvent("e1", "rename the file", ""))

	ev := chatEvent("e2", "notes.md", "")
	ev.Source, ev.Origin, ev.Actor.ID = "mail", event.Address{Connector: "mail", Channel: "jake@example.com"}, "jake@example.com"
	h.llm.script(call{name: "reply", args: `{"spoken":"Renamed."}`})
	if task := h.runNext(t, ev); task.Resume == nil {
		t.Fatal("answer from another connector did not resume the question")
	}
}

// The reported failure: asked to clear reminders, the model called one read
// 12 times, never tried the tool that would have done the job, and then said
// there was nothing to clear. The repeat closes the tool so the loop can't
// continue (D-033), and the turn still ends with a correct-looking answer, so
// the user is not warned about it — the session keeps the record (D-037).
func TestRepeatedReadClosesTheToolAndReportsIt(t *testing.T) {
	h := newHarness(t, statusServer())
	h.llm.script(
		call{name: "status_quiet", args: `{}`},
		call{name: "status_quiet", args: `{}`}, // refused: use the result or vary the arguments
		call{name: "status_quiet", args: `{}`}, // still stuck: the tool is closed
		call{name: "reply", args: `{"spoken":"I couldn't find anything to clear."}`},
	)
	h.runNext(t, chatEvent("e1", "clear my reminders for today", ""))

	// After the repeat the tool is gone from the schema, so it cannot be called again.
	last := h.llm.offered[len(h.llm.offered)-1]
	for _, name := range last {
		if name == "status_quiet" {
			t.Fatalf("status_quiet still offered after a repeat: %v", last)
		}
	}
	if len(last) == 0 {
		t.Fatal("closing a tool emptied the menu")
	}

	// The answer arrived, so the reply stays clean.
	sent := h.chat.sent[len(h.chat.sent)-1]
	if strings.Contains(sent, "⚠️") {
		t.Fatalf("a recovered repeat was reported to the user:\n%s", sent)
	}

	// The record is kept for the transcript and for reflection.
	ex := h.closeSession(t)
	if o := ex[0].Outcome; o == nil || !strings.Contains(strings.Join(o.Problems, "\n"),
		"I kept calling status_quiet the same way (3 times)") {
		t.Fatalf("the repeat was not recorded in the session: %+v", o)
	}
}

// Stopping early promotes the repeats that caused it, so the thin answer is
// explained (D-037, D-039).
func TestStallPromotesTheRepeatsThatCausedIt(t *testing.T) {
	h := newHarness(t, statusServer())
	h.llm.script(
		call{name: "status_quiet", args: `{}`},
		call{name: "status_quiet", args: `{}`}, // an exact repeat, refused
		call{name: "status_quiet", args: `{"window":"2h"}`},
		call{name: "status_quiet", args: `{"window":"3h"}`},
		call{name: "reply", args: `{"spoken":"Partly done."}`},
	)
	h.runNext(t, chatEvent("e1", "loop forever", ""))

	sent := h.chat.sent[len(h.chat.sent)-1]
	for _, want := range []string{
		"⚠️ I didn't finish this cleanly:",
		"I called status_quiet twice the same way",
		"told me nothing new, so I stopped digging",
	} {
		if !strings.Contains(sent, want) {
			t.Fatalf("reply missing %q:\n%s", want, sent)
		}
	}
}

// Long honest work is not a loop: many distinct calls each returning something
// new must not be cut off, which a call cap used to do (D-039).
func TestManyProductiveCallsAreNotStopped(t *testing.T) {
	mem, fs := memoryServer(t)
	for i := 0; i < 20; i++ {
		_ = fs.Write(fmt.Sprintf("users/jake/note%02d.md", i), fmt.Sprintf("unique body %d", i))
	}
	h := newHarness(t, mem)
	var script []call
	for i := 0; i < 20; i++ {
		script = append(script, call{name: "memory_grep",
			args: fmt.Sprintf(`{"pattern":"unique body %d","scope":"user"}`, i)})
	}
	script = append(script, call{name: "reply", args: `{"spoken":"Read all twenty."}`})
	h.llm.script(script...)
	h.runNext(t, chatEvent("e1", "read every note", ""))

	sent := h.chat.sent[len(h.chat.sent)-1]
	if sent != "Read all twenty." {
		t.Fatalf("sent = %q, want the plain reply with no stall warning", sent)
	}
}

// Widening a search that came back empty is the right next move, so the same
// tool with different arguments always runs (D-033).
func TestSameToolWithDifferentArgumentsIsNotBlocked(t *testing.T) {
	h := newHarness(t, searchServer())
	h.llm.script(
		call{name: "search_recent", args: `{"days":1}`},
		call{name: "search_recent", args: `{"days":7}`},
		call{name: "reply", args: `{"spoken":"Found one update this week."}`},
	)
	h.runNext(t, chatEvent("e1", "any recent updates?", ""))

	// Both argument sets ran, and nothing was closed or reported as a problem.
	for _, offered := range h.llm.offered {
		found := false
		for _, name := range offered {
			found = found || name == "search_recent"
		}
		if !found {
			t.Fatalf("search_recent was withdrawn after a different-argument call: %v", offered)
		}
	}
	sent := h.chat.sent[len(h.chat.sent)-1]
	if sent != "Found one update this week." {
		t.Fatalf("sent = %q, want the plain reply with no warning block", sent)
	}
	results := 0
	for _, m := range h.llm.requests[len(h.llm.requests)-1] {
		if m.Role == llm.RoleTool {
			results++
			if strings.Contains(m.Content, "not run again") {
				t.Fatalf("a different-argument call was refused: %s", m.Content)
			}
		}
	}
	if results != 2 {
		t.Fatalf("tool results = %d, want 2 real calls", results)
	}
}

// searchServer answers by window, so a one-day search is empty and a week isn't.
func searchServer() *mcpserver.Server {
	s := mcpserver.New("search", "")
	s.Add(mcpserver.Tool{Name: "recent", ReadOnly: true, InputSchema: json.RawMessage(
		`{"type":"object","properties":{"days":{"type":"integer"}},"required":["days"]}`),
		Handler: func(_ context.Context, args json.RawMessage) (string, error) {
			var in struct{ Days int }
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			if in.Days < 7 {
				return "(nothing in the last " + fmt.Sprint(in.Days) + " day(s))", nil
			}
			return "one update: release 1.2", nil
		}})
	return s
}

// A failed turn reaches the next one as what the person was shown: the
// delivered reply already carries the failure block, so no separate note is
// injected between turns (D-033, D-060).
func TestNextTurnSeesWhatFailedAsDelivered(t *testing.T) {
	h := newHarness(t, statusServer())
	h.llm.script(
		call{name: "status_quiet", args: `{}`},
		call{name: "status_quiet", args: `{}`},
		call{name: "status_quiet", args: `{"window":"2h"}`},
		call{name: "status_quiet", args: `{"window":"3h"}`},
		call{name: "reply", args: `{"spoken":"Partly done."}`},
	)
	h.runNext(t, chatEvent("e1", "clear my reminders", ""))

	h.llm.script(call{name: "reply", args: `{"spoken":"ok"}`})
	h.runNext(t, chatEvent("e2", "try again", ""))

	req := h.llm.requests[len(h.llm.requests)-1]
	for i, m := range req {
		if strings.HasPrefix(m.Content, "<outcome") {
			t.Fatalf("an outcome note was injected: %q", m.Content)
		}
		if m.Content == "try again" {
			prev := req[i-1]
			if prev.Role != llm.RoleAssistant || !strings.Contains(prev.Content, "⚠️ I didn't finish this cleanly") {
				t.Fatalf("the turn before the request is %+v, want the delivered reply with its failures", prev)
			}
		}
	}
}

// A turn that sent nothing is recorded as code's account of it, so the next
// turn still knows what failed (D-060).
func TestTurnWithoutReplyRecordsWhatFailed(t *testing.T) {
	h := newHarness(t)
	h.llm.script(call{invalid: true}, call{invalid: true})
	h.runNext(t, chatEvent("e1", "hello?", ""))

	h.llm.script(call{name: "reply", args: `{"spoken":"ok"}`})
	h.runNext(t, chatEvent("e2", "again", ""))

	var note string
	for _, m := range h.llm.requests[len(h.llm.requests)-1] {
		if m.Role == llm.RoleAssistant && strings.HasPrefix(m.Content, noReply) {
			note = m.Content
		}
	}
	if !strings.Contains(note, "couldn't put together a usable tool call") {
		t.Fatalf("no-reply note = %q", note)
	}
}

// The strategy's closing call is not recorded; the delivered text is, once.
func TestHistoryHoldsTheDeliveredReplyNotTheReplyCall(t *testing.T) {
	h := newHarness(t)
	h.llm.script(call{name: "reply", args: `{"spoken":"Hey."}`})
	h.runNext(t, chatEvent("e1", "hey", ""))

	msgs := h.sessions.History("jake", time.Now())
	if len(msgs) != 2 || msgs[1].Role != llm.RoleAssistant || msgs[1].Content != "Hey." || len(msgs[1].ToolCalls) != 0 {
		t.Fatalf("history = %+v, want the request and the delivered reply", msgs)
	}
}

// A fired reminder is the note coming due, not a question about the schedule:
// the directive tells the model to say it, because it had been repeating the
// confirmation it gave when the reminder was created (D-035).
func TestTimerTurnIsBriefedToRemind(t *testing.T) {
	h := newHarness(t)
	h.llm.script(call{name: "reply", args: `{"spoken":"Time to leave for basketball with Damian."}`})

	ev := chatEvent("e1", "[reminder due: basketball] leave for basketball with Damian", "")
	ev.Kind = event.KindTimer
	h.runNext(t, ev)

	var directive string
	for _, m := range h.llm.requests[0] {
		if strings.Contains(m.Content, `<phase name="turn">`) {
			directive = m.Content
		}
	}
	if directive == "" {
		t.Fatalf("no turn directive:\n%+v", h.llm.requests[0])
	}
	for _, want := range []string{
		"note you left yourself",
		"the way a person reminds someone",
		// It must know it can go and find the context the note left out (D-041).
		"search memory for the words in the note",
	} {
		if !strings.Contains(directive, want) {
			t.Fatalf("timer directive missing %q:\n%s", want, directive)
		}
	}
}

// An ordinary message must not be told it is a reminder coming due.
func TestMessageTurnIsNotBriefedToRemind(t *testing.T) {
	h := newHarness(t)
	h.llm.script(call{name: "reply", args: `{"spoken":"Hey."}`})
	h.runNext(t, chatEvent("e1", "hey", ""))

	for _, m := range h.llm.requests[0] {
		if strings.Contains(m.Content, "note you left yourself") {
			t.Fatalf("a plain message got the timer briefing:\n%s", m.Content)
		}
	}
}

// A reminder lands long after the person last wrote, so it pings them. The ID
// used is the connector's user ID from the inbound message (D-036).
func TestTimerReplyPingsTheUser(t *testing.T) {
	h := newHarness(t)
	pinger := &mentioningChat{}
	h.out.Register("chat", pinger)

	h.llm.script(call{name: "reply", args: `{"spoken":"Time to leave for basketball."}`})
	ev := chatEvent("e1", "[reminder due: basketball] leave for basketball", "")
	ev.Kind = event.KindTimer
	h.runNext(t, ev)

	if got := pinger.sent[len(pinger.sent)-1]; got != "<@u1> Time to leave for basketball." {
		t.Fatalf("sent = %q, want the reply addressed to the user", got)
	}
}

// An answer to something the person just asked needs no ping.
func TestMessageReplyDoesNotPing(t *testing.T) {
	h := newHarness(t)
	pinger := &mentioningChat{}
	h.out.Register("chat", pinger)

	h.llm.script(call{name: "reply", args: `{"spoken":"Hey."}`})
	h.runNext(t, chatEvent("e1", "hey", ""))

	if got := pinger.sent[len(pinger.sent)-1]; got != "Hey." {
		t.Fatalf("sent = %q, want no ping", got)
	}
}

// A connector with no mention syntax is left alone.
func TestTimerReplyUnchangedWithoutMentions(t *testing.T) {
	h := newHarness(t)
	h.llm.script(call{name: "reply", args: `{"spoken":"Time to leave."}`})
	ev := chatEvent("e1", "[reminder due: x] leave", "")
	ev.Kind = event.KindTimer
	h.runNext(t, ev)

	if got := h.chat.sent[len(h.chat.sent)-1]; got != "Time to leave." {
		t.Fatalf("sent = %q, want the reply unchanged", got)
	}
}

// mentioningChat is a channel that can ping, like Discord.
type mentioningChat struct{ chat }

func (c *mentioningChat) Mention(userID string) string { return "<@" + userID + ">" }

// A loop must be findable in the logs by tag, with the counters that explain
// it, not just a thin warning (D-041).
func TestStallIsLogged(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(telemetry.NewHandler(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))))
	defer slog.SetDefault(prev)

	h := newHarness(t, statusServer())
	h.llm.script(
		call{name: "status_quiet", args: `{}`},
		call{name: "status_quiet", args: `{}`}, // refused
		call{name: "status_quiet", args: `{}`}, // refused again: the tool closes
		call{name: "status_hush", args: `{}`},  // a different tool, the same answer
		call{name: "reply", args: `{"spoken":"Partly done."}`},
	)
	task := h.runNext(t, chatEvent("e1", "loop forever", ""))

	var repeated, closed, stalled map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		switch msg, _ := rec["msg"].(string); {
		case strings.Contains(msg, "[TOOL_CALL_REPEATED]"):
			repeated = rec
		case strings.Contains(msg, "[TOOL_CLOSED]"):
			closed = rec
		case strings.Contains(msg, "[TURN_STALLED]"):
			stalled = rec
		}
	}
	if repeated == nil || closed == nil || stalled == nil {
		var tags []string
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			var rec map[string]any
			if json.Unmarshal([]byte(line), &rec) == nil {
				tags = append(tags, rec["msg"].(string))
			}
		}
		t.Fatalf("missing loop records: repeated=%v closed=%v stalled=%v\nsaw:\n%s",
			repeated != nil, closed != nil, stalled != nil, strings.Join(tags, "\n"))
	}
	if repeated["tool"] != "status_quiet" || repeated["cat"] != "action" {
		t.Fatalf("repeat record = %v", repeated)
	}
	// The stall line carries the counters that explain why the turn stopped.
	for _, k := range []string{"steps", "stale", "closed", "distinct_results", "conversation_bytes", "reason"} {
		if _, ok := stalled[k]; !ok {
			t.Fatalf("stall record missing %q: %v", k, stalled)
		}
	}
	if stalled["task"] != task.ID || stalled["cat"] != "action" {
		t.Fatalf("stall record is not part of the turn's chain: %v", stalled)
	}
}
