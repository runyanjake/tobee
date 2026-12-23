package llm

import "unicode/utf8"

// An estimate for English text. The `llm call` log has prompt_bytes and
// prompt_tokens to check it against.
const BytesPerToken = 4

func (m Message) Size() int {
	n := len(m.Content)
	for _, tc := range m.ToolCalls {
		n += len(tc.Function.Name) + len(tc.Function.Arguments)
	}
	return n
}

func Size(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		n += m.Size()
	}
	return n
}

type Window struct {
	ContextTokens int
	MaxTokens     int
}

func (w Window) PromptBytes() int {
	return max(w.ContextTokens-w.MaxTokens, 0) * BytesPerToken
}

func (w Window) HistoryBytes() int {
	return w.PromptBytes() / 4
}

func Clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…[truncated]"
}
