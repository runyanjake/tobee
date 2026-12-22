package llm

import "unicode/utf8"

// BytesPerToken converts the model's token window into the byte budgets the
// harness measures with. It is an estimate for English text; the `llm call`
// log carries both prompt_bytes and the server's prompt_tokens, so the ratio
// can be checked against real traffic.
const BytesPerToken = 4

// Size is a message's share of the prompt: its text, plus the name and
// arguments of each tool call. Every budget measures with this one function.
func (m Message) Size() int {
	n := len(m.Content)
	for _, tc := range m.ToolCalls {
		n += len(tc.Function.Name) + len(tc.Function.Arguments)
	}
	return n
}

// Size is the total Size of msgs.
func Size(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		n += m.Size()
	}
	return n
}

// Window is the model's context window, and the byte budgets derived from it.
// Deriving them from one number keeps history, the live session and the turn
// backstop consistent with the prompt the model can actually take.
type Window struct {
	ContextTokens int // the server's context size (llama.cpp n_ctx, Ollama num_ctx)
	MaxTokens     int // held back for the completion
}

// PromptBytes is the most a single request may carry before the server would
// reject it or drop the start of it.
func (w Window) PromptBytes() int {
	return max(w.ContextTokens-w.MaxTokens, 0) * BytesPerToken
}

// HistoryBytes is the share of the prompt given to the person's earlier
// exchanges: a quarter, leaving the rest for the system prompt and the turn.
func (w Window) HistoryBytes() int {
	return w.PromptBytes() / 4
}

// Clip cuts s to at most n bytes without splitting a UTF-8 sequence, and
// marks the cut.
func Clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…[truncated]"
}
