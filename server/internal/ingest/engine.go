package ingest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/runyanjake/tobee/internal/event"
)

type Emit func(event.Event)

type Source interface {
	Name() string
	Run(ctx context.Context, emit Emit) error
}

type Sink interface {
	Enqueue(event.Event) error
}

// Admission decides whether an event with an actor becomes a task, and returns
// the user it belongs to. It logs its own denials.
type Admission func(ctx context.Context, ev event.Event) (person string, ok bool)

const (
	minBackoff = time.Second
	maxBackoff = time.Minute

	healthyRun = time.Minute
)

const dedupSize = 1024

type Engine struct {
	sink  Sink
	admit Admission

	mu      sync.Mutex
	ctx     context.Context
	sources map[string]*running
	seen    map[string]bool
	order   []string
}

type running struct {
	src    Source
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	up       bool
	restarts int
	admitted int
	dropped  int
	lastErr  string
	lastAt   time.Time
}

func New(sink Sink, admit Admission) *Engine {
	return &Engine{
		sink:    sink,
		admit:   admit,
		sources: make(map[string]*running),
		seen:    make(map[string]bool),
	}
}

func (e *Engine) Register(src Source) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	name := src.Name()
	if _, dup := e.sources[name]; dup {
		return fmt.Errorf("ingest: source %q already registered", name)
	}
	r := &running{src: src}
	e.sources[name] = r
	if e.ctx != nil {
		e.launch(r)
	}
	slog.Info("ingest: source registered", "source", name, "running", e.ctx != nil)
	return nil
}

func (e *Engine) Unregister(name string) error {
	e.mu.Lock()
	r, ok := e.sources[name]
	delete(e.sources, name)
	e.mu.Unlock()
	if !ok {
		return fmt.Errorf("ingest: source %q not registered", name)
	}
	if r.cancel != nil {
		r.cancel()
		<-r.done
	}
	slog.Info("ingest: source unregistered", "source", name)
	return nil
}

func (e *Engine) Start(ctx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ctx = ctx
	for _, r := range e.sources {
		e.launch(r)
	}
}

func (e *Engine) Wait() {
	e.mu.Lock()
	var dones []chan struct{}
	for _, r := range e.sources {
		if r.done != nil {
			dones = append(dones, r.done)
		}
	}
	e.mu.Unlock()
	for _, d := range dones {
		<-d
	}
}

func (e *Engine) launch(r *running) {
	ctx, cancel := context.WithCancel(e.ctx)
	r.cancel = cancel
	r.done = make(chan struct{})
	go e.supervise(ctx, r)
}

func (e *Engine) supervise(ctx context.Context, r *running) {
	defer close(r.done)
	name := r.src.Name()
	emit := func(ev event.Event) { e.accept(ctx, r, ev) }
	backoff := minBackoff
	for {
		r.setUp(true, "")
		started := time.Now()
		err := r.src.Run(ctx, emit)
		r.setUp(false, errString(err))
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > healthyRun {
			backoff = minBackoff
		}
		slog.Error("ingest: source stopped; restarting",
			"source", name, "err", err, "backoff", backoff)
		r.mu.Lock()
		r.restarts++
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// Dedup runs before admission, so a redelivered event never counts against a
// user's rate limit twice.
func (e *Engine) accept(ctx context.Context, r *running, ev event.Event) {
	name := r.src.Name()
	if ev.Source == "" {
		ev.Source = name
	}
	if ev.ID == "" {
		ev.ID = randomID()
	}
	if ev.Received.IsZero() {
		ev.Received = time.Now()
	}

	e.mu.Lock()
	key := ev.Source + "\x00" + ev.ID
	duplicate := e.seen[key]
	if !duplicate {
		e.remember(key)
	}
	e.mu.Unlock()

	if duplicate {
		slog.Debug("ingest: duplicate event dropped", "source", ev.Source, "id", ev.ID)
		return
	}
	if ev.Actor.ID != "" {
		person, ok := e.admit(ctx, ev)
		if !ok {
			r.count(false)
			return
		}
		ev.Actor.Person = person
	}
	if err := e.sink.Enqueue(ev); err != nil {
		r.count(false)
		slog.Error("ingest: enqueue failed; dropping", "source", ev.Source, "id", ev.ID, "err", err)
		return
	}
	r.count(true)
	slog.Debug("ingest: event admitted", "source", ev.Source, "id", ev.ID, "kind", ev.Kind,
		"connector", ev.Origin.Connector, "channel", ev.Origin.Channel, "actor", ev.Actor.ID)
}

func (e *Engine) remember(key string) {
	e.seen[key] = true
	e.order = append(e.order, key)
	if len(e.order) > dedupSize {
		delete(e.seen, e.order[0])
		e.order = e.order[1:]
	}
}

func (e *Engine) Names() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, 0, len(e.sources))
	for n := range e.sources {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (r *running) setUp(up bool, lastErr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.up = up
	if lastErr != "" {
		r.lastErr = lastErr
	}
}

func (r *running) count(admitted bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if admitted {
		r.admitted++
		r.lastAt = time.Now()
	} else {
		r.dropped++
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func randomID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
