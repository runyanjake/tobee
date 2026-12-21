package llm

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSizeCountsTextAndToolCalls(t *testing.T) {
	msgs := []Message{
		{Role: RoleUser, Content: "hello"},
		{Role: RoleAssistant, ToolCalls: []ToolCall{{Function: FunctionCall{Name: "memory_read", Arguments: `{"a":1}`}}}},
	}
	if got := Size(msgs); got != 5+11+7 {
		t.Fatalf("Size = %d", got)
	}
}

func TestWindowBudgets(t *testing.T) {
	w := Window{ContextTokens: 12288, MaxTokens: 2048}
	if w.PromptBytes() != 40960 || w.HistoryBytes() != 10240 {
		t.Fatalf("prompt %d, history %d", w.PromptBytes(), w.HistoryBytes())
	}
	if (Window{ContextTokens: 100, MaxTokens: 200}).PromptBytes() != 0 {
		t.Fatal("a window smaller than the completion went negative")
	}
}

func TestClipKeepsRunesWhole(t *testing.T) {
	s := strings.Repeat("a", 9) + "é"
	if got := Clip(s, 10); !utf8.ValidString(got) || got != strings.Repeat("a", 9)+"…[truncated]" {
		t.Fatalf("Clip = %q", got)
	}
	if Clip("short", 10) != "short" {
		t.Fatal("Clip changed a short string")
	}
}
