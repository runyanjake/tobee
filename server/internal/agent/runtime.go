package agent

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/internal/store"
	"github.com/runyanjake/tobee/internal/telemetry"
	"github.com/runyanjake/tobee/internal/users"
	"github.com/runyanjake/tobee/server/internal/delivery"
	"github.com/runyanjake/tobee/server/internal/llm"
	"github.com/runyanjake/tobee/server/internal/session"
	"github.com/runyanjake/tobee/server/internal/taskqueue"
)

const (
	reactReceived  = "✅"
	reactPlanning  = "🧠"
	reactExecuting = "💭"
	reactFailed    = "❌"
)

type Config struct {
	TurnBudget time.Duration
}

type Runtime struct {
	queue    *taskqueue.Queue
	ctxb     *ContextBuilder
	out      *delivery.Router
	strategy Strategy
	sessions *session.Store
	users    *users.Directory
	cfg      Config
}

func NewRuntime(queue *taskqueue.Queue, ctxb *ContextBuilder, out *delivery.Router, strategy Strategy, cfg Config) *Runtime {
	if cfg.TurnBudget <= 0 {
		cfg.TurnBudget = 2 * time.Minute
	}
	return &Runtime{queue: queue, ctxb: ctxb, out: out, strategy: strategy, cfg: cfg}
}

func (r *Runtime) WithSessions(s *session.Store) *Runtime {
	r.sessions = s
	return r
}

func (r *Runtime) WithUsers(d *users.Directory) *Runtime {
	r.users = d
	return r
}

func (r *Runtime) Start(ctx context.Context) {
	go func() {
		slog.Info("agent: runtime started", "strategy", r.strategy.Name(), "channels", r.out.Names())
		for {
			task, err := r.queue.Next(ctx)
			if err != nil {
				slog.Info("agent: runtime stopped")
				return
			}
			r.run(ctx, task)
		}
	}()
}

func (r *Runtime) run(parent context.Context, task *taskqueue.Task) {
	ctx, cancel := context.WithTimeout(parent, r.cfg.TurnBudget)
	defer cancel()

	ev := task.Event
	ctx = scope.With(ctx, scope.FromEvent(ev))

	ctx = telemetry.With(ctx, "task", task.ID)
	log := telemetry.Logger(ctx)

	log.Info("agent: turn begin", "attempt", task.Attempts)
	inputAttrs := []any{
		"source", ev.Source, "kind", ev.Kind,
		"connector", ev.Origin.Connector, "channel", ev.Origin.Channel,
		"user", ev.Actor.ID, "user_name", ev.Actor.Name,
		telemetry.Content("content", ev.Content),
	}
	if res := task.Resume; res != nil {
		inputAttrs = append(inputAttrs, "resumes", res.TaskID,
			telemetry.Content("request", res.Request), telemetry.Content("question", res.Question))
	}
	telemetry.Log(ctx, slog.LevelInfo, telemetry.Input, "agent: input", inputAttrs...)

	loc, ok := r.admit(ctx, ev)
	if !ok {
		r.queue.Done(task)
		return
	}

	turn := &Turn{
		Ctx:          ctx,
		Task:         task,
		Event:        ev,
		Conversation: NewConversation(r.ctxb.ComposeSystem(ctx, ev, loc), r.history(ev)),
		out:          r.out,
	}
	turn.React(reactReceived)

	r.strategy.Handle(turn)

	if turn.Await != nil {
		r.park(turn)
		return
	}
	r.addressUser(turn)
	r.deliver(turn)
	r.record(turn)
	r.queue.Done(task)
}

func (r *Runtime) admit(ctx context.Context, ev event.Event) (*time.Location, bool) {
	if r.users == nil {
		return nil, true
	}
	u, ok := r.users.Current(ctx, ev.Actor.Person)
	if !ok {
		return nil, true
	}
	if u.Status != store.StatusActive {
		telemetry.Logger(ctx).Warn("authz: denied", "user", u.ID, "reason", "disabled")
		return nil, false
	}
	return users.Location(u, time.Local), true
}

func (r *Runtime) history(ev event.Event) []llm.Message {
	if r.sessions == nil {
		return nil
	}
	return r.sessions.History(ev.Actor.Person, time.Now())
}

func (r *Runtime) record(t *Turn) {
	if r.sessions == nil {
		return
	}
	reply := t.Reply
	if reply == "" {
		reply = strings.TrimSpace(noReply + "\n\n" + renderReply(replyArgs{}, nil, t.Actions, t.Problems))
	}
	msgs := append(t.Conversation.TurnMessages(), llm.Message{Role: llm.RoleAssistant, Content: reply})
	r.sessions.Record(t.Event.Actor.Person, session.Exchange{
		At:        time.Now(),
		Connector: t.Event.Origin.Connector,
		Channel:   t.Event.Origin.Channel,
		UserName:  t.Event.Actor.Name,
		Messages:  msgs,
		Outcome:   outcome(t),
	})
}

const noReply = "(no reply was sent)"

func outcome(t *Turn) *session.Outcome {
	o := &session.Outcome{Status: "replied", Steps: t.Steps}
	if t.Await != nil {
		o.Status = "parked"
	} else if t.Reply == "" {
		o.Status = "no reply"
	}
	for _, a := range t.Actions {
		mark := "✅"
		if !a.OK {
			mark = "❌"
		}
		o.Acted = append(o.Acted, fmt.Sprintf("%s %s: %s", mark, a.Tool, a.Result))
	}
	for _, p := range t.Problems {
		line := p.Detail
		if p.Recovered {
			line += " (recovered)"
		}
		o.Problems = append(o.Problems, line)
	}
	if !o.Notable() {
		return nil
	}
	return o
}

func (r *Runtime) addressUser(t *Turn) {
	if t.Reply == "" || t.Event.Kind != event.KindTimer {
		return
	}
	if m := r.out.Mention(t.Event.Origin.Connector, t.Event.Actor.ID); m != "" {
		t.Reply = m + " " + t.Reply
	}
}

func (r *Runtime) park(t *Turn) {
	telemetry.Log(t.Ctx, slog.LevelInfo, telemetry.Output, "agent: output",
		"kind", "question", "connector", t.Event.Origin.Connector, "channel", t.Event.Origin.Channel,
		telemetry.Content("content", t.Await.Question))
	if err := r.queue.Park(t.Task, t.Await.Question, t.Await.Keys, t.Pending); err != nil {
		telemetry.Logger(t.Ctx).Error("agent: park failed; the answer will start a fresh task", "err", err)
		r.queue.Done(t.Task)
	}
	t.clearReactions()
	telemetry.Logger(t.Ctx).Info("agent: turn parked awaiting user", "keys", len(t.Await.Keys))
}

func (r *Runtime) deliver(t *Turn) {
	ev := t.Event
	log := telemetry.Logger(t.Ctx)
	if t.Reply == "" {
		log.Warn("agent: turn produced no reply text")
	} else {
		telemetry.Log(t.Ctx, slog.LevelInfo, telemetry.Output, "agent: output",
			"kind", "reply", "connector", ev.Origin.Connector, "channel", ev.Origin.Channel,
			"thread", ev.Origin.Thread, telemetry.Content("content", t.Reply))
		if _, err := r.out.Send(t.Ctx, ev.Origin, t.Reply); err != nil {
			log.Error("agent: deliver failed", "err", err)
		}
	}

	if t.Reply == "" {
		t.React(reactFailed)
	} else {
		t.clearReactions()
	}

	log.Info("agent: turn end", "replied", t.Reply != "")
}
