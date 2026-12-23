package llm

import (
	"context"
	"encoding/json"
	"errors"
)

type Model interface {
	Decide(ctx context.Context, msgs []Message, tools []ToolSpec) (*Decision, error)
}

var ErrInvalidDecision = errors.New("model output is not a valid tool choice")

type ToolSpec struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	Category    Category
}

type Category string

const (
	CategoryRead     Category = "read"
	CategoryWrite    Category = "write"
	CategoryExternal Category = "external"
	CategoryFinish   Category = "finish"
)

type Decision struct {
	Call ToolCall

	Reasoning string
	Raw       string
	Finish    string
	Usage     Usage
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}
