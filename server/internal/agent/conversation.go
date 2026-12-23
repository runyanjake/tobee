package agent

import "github.com/runyanjake/tobee/server/internal/llm"

type Conversation struct {
	Messages []llm.Message

	turnStart  int
	unrecorded map[int]bool

	logged int
}

func NewConversation(systemPrompt string, history []llm.Message) *Conversation {
	msgs := make([]llm.Message, 0, 8+len(history))
	if systemPrompt != "" {
		msgs = append(msgs, llm.Message{Role: llm.RoleSystem, Content: systemPrompt})
	}
	msgs = append(msgs, history...)
	return &Conversation{Messages: msgs, turnStart: len(msgs), unrecorded: map[int]bool{}}
}

// Never mutate earlier messages: every request resends them.
func (c *Conversation) Append(m llm.Message) {
	c.Messages = append(c.Messages, m)
}

func (c *Conversation) AppendHarness(m llm.Message) {
	c.unrecorded[len(c.Messages)] = true
	c.Messages = append(c.Messages, m)
}

func (c *Conversation) Unrecord() {
	if len(c.Messages) > c.turnStart {
		c.unrecorded[len(c.Messages)-1] = true
	}
}

func (c *Conversation) Bytes() int {
	return llm.Size(c.Messages)
}

func (c *Conversation) TurnMessages() []llm.Message {
	var out []llm.Message
	for i := c.turnStart; i < len(c.Messages); i++ {
		if !c.unrecorded[i] {
			out = append(out, c.Messages[i])
		}
	}
	return out
}
