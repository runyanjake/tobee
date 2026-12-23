package email

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/runyanjake/tobee/internal/event"
	"github.com/runyanjake/tobee/internal/scope"
	"github.com/runyanjake/tobee/server/internal/ingest"
	"github.com/runyanjake/tobee/server/internal/mcpserver"
)

const Name = "email"

type Config struct {
	IMAPAddr string
	SMTPAddr string
	Username string
	Password string
	From     string
	// Known reports whether an address belongs to an active, linked user: the only
	// senders read past the envelope and the only recipients mail goes to.
	Known    func(ctx context.Context, address string) bool
	Mailbox  string
	Interval time.Duration
}

type Mailbox struct {
	cfg Config

	mu       sync.Mutex
	subjects map[string]string
	polls    int
	received int
	sent     int
	lastPoll time.Time
	lastErr  string
}

func New(cfg Config) (*Mailbox, error) {
	if cfg.IMAPAddr == "" || cfg.SMTPAddr == "" || cfg.Username == "" || cfg.Password == "" || cfg.From == "" {
		return nil, fmt.Errorf("email: IMAP address, SMTP address, username, password, and from address are required")
	}
	if cfg.Known == nil {
		return nil, fmt.Errorf("email: a known-sender check is required")
	}
	if cfg.Mailbox == "" {
		cfg.Mailbox = "INBOX"
	}
	if cfg.Interval <= 0 {
		cfg.Interval = time.Minute
	}
	return &Mailbox{cfg: cfg, subjects: make(map[string]string)}, nil
}

func (m *Mailbox) Name() string { return Name }

func (m *Mailbox) Run(ctx context.Context, emit ingest.Emit) error {
	slog.Info("email: polling", "mailbox", m.cfg.Mailbox, "interval", m.cfg.Interval)
	ticker := time.NewTicker(m.cfg.Interval)
	defer ticker.Stop()
	for {
		m.pollOnce(ctx, emit)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (m *Mailbox) pollOnce(ctx context.Context, emit ingest.Emit) {
	msgs, err := m.poll(ctx)
	m.mu.Lock()
	m.polls++
	m.lastPoll = time.Now()
	if err != nil {
		m.lastErr = err.Error()
	}
	m.mu.Unlock()
	if err != nil {
		slog.Warn("email: poll failed", "err", err)
	}
	for _, msg := range msgs {
		m.mu.Lock()
		m.received++
		if msg.MessageID != "" {
			m.subjects[msg.MessageID] = msg.Subject
		}
		m.mu.Unlock()
		emit(msg.event())
	}
}

func (m *Mailbox) Send(ctx context.Context, to event.Address, text string) (string, error) {
	m.mu.Lock()
	subject, ok := m.subjects[to.Thread]
	m.mu.Unlock()
	switch {
	case ok && !strings.HasPrefix(strings.ToLower(subject), "re:"):
		subject = "Re: " + subject
	case !ok:
		subject = "Message from tobee"
	}
	return m.send(ctx, to.Channel, subject, text, to.Thread)
}

func (m *Mailbox) send(ctx context.Context, to, subject, body, inReplyTo string) (string, error) {
	if !m.cfg.Known(ctx, normalize(to)) {
		return "", fmt.Errorf("email: %s is not a linked tobee user", to)
	}
	id, err := m.smtpSend(to, subject, body, inReplyTo)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	m.sent++
	m.subjects[id] = subject
	m.mu.Unlock()
	slog.Info("email: sent", "to", to, "subject", subject, "message_id", id)
	return id, nil
}

func (m *Mailbox) Server(instructions string) *mcpserver.Server {
	srv := mcpserver.New(Name, instructions)
	srv.Add(mcpserver.Tool{
		Name: "send",
		Description: "Send an email to a tobee user's linked address. Your reply to the current conversation is " +
			"sent automatically; do not use this for it.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"to":      {"type": "string", "description": "Recipient address. Must be an email account linked to an active tobee user."},
				"subject": {"type": "string", "description": "Subject line."},
				"body":    {"type": "string", "description": "Plain-text body."}
			},
			"required": ["to", "subject", "body"]
		}`),
		OpenWorld: true,
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				To      string `json:"to"`
				Subject string `json:"subject"`
				Body    string `json:"body"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", fmt.Errorf("invalid args: %w", err)
			}

			if sc, ok := scope.From(ctx); ok && sc.Connector == Name && sc.Channel == normalize(in.To) {
				return "", fmt.Errorf("that is the current sender; your reply is delivered automatically, so call reply instead")
			}
			id, err := m.send(ctx, strings.TrimSpace(in.To), strings.TrimSpace(in.Subject), in.Body, "")
			if err != nil {
				return "", err
			}
			return "sent " + id, nil
		},
	})
	return srv
}

func normalize(addr string) string {
	return strings.ToLower(strings.TrimSpace(addr))
}
