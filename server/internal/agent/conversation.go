package agent

import "github.com/runyanjake/tobee/server/internal/llm"

// Conversation is one task's chat; the whole list is resent on each stateless call.
type Conversation struct {
	Messages []llm.Message

	// turnStart is where this turn's messages begin, after the system
	// prompt and session history; unrecorded marks the messages that are
	// never saved to the session: harness directives and nudges, and the
	// strategy's own closing call, whose delivered text the runtime records.
	turnStart  int
	unrecorded map[int]bool

	logged int // Messages already written to the debug log (see logNewMessages)
}

func NewConversation(systemPrompt string, history []llm.Message) *Conversation {
	msgs := make([]llm.Message, 0, 8+len(history))
	if systemPrompt != "" {
		msgs = append(msgs, llm.Message{Role: llm.RoleSystem, Content: systemPrompt})
	}
	msgs = append(msgs, history...)
	return &Conversation{Messages: msgs, turnStart: len(msgs), unrecorded: map[int]bool{}}
}

// Append adds a message; never mutate earlier positions, every call resends them.
func (c *Conversation) Append(m llm.Message) {
	c.Messages = append(c.Messages, m)
}

// AppendHarness adds a message the harness wrote rather than the user or model.
func (c *Conversation) AppendHarness(m llm.Message) {
	c.unrecorded[len(c.Messages)] = true
	c.Messages = append(c.Messages, m)
}

// Unrecord keeps the last message out of the session. A strategy calls it on
// the call that ends the turn: what the person received is recorded instead.
func (c *Conversation) Unrecord() {
	if len(c.Messages) > c.turnStart {
		c.unrecorded[len(c.Messages)-1] = true
	}
}

// Bytes is the rough size of the conversation, used as a backstop against a
// turn growing past the model's context window (D-039).
func (c *Conversation) Bytes() int {
	return llm.Size(c.Messages)
}

// TurnMessages is this turn's user, model, and tool messages, without the
// unrecorded ones: what gets saved to the session.
func (c *Conversation) TurnMessages() []llm.Message {
	var out []llm.Message
	for i := c.turnStart; i < len(c.Messages); i++ {
		if !c.unrecorded[i] {
			out = append(out, c.Messages[i])
		}
	}
	return out
}
