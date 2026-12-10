// Package llm is the harness's only view of a model.
//
// The agent loop depends on Provider and nothing else, so swapping Ollama for
// another backend means writing one new type, not touching the loop.
package llm

import (
	"context"
	"encoding/json"
	"strconv"
)

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type ToolCall struct {
	ID        string `json:",omitempty"`
	Name      string
	Arguments map[string]any
}

type Message struct {
	Role       Role
	Content    string
	ToolCalls  []ToolCall // assistant messages only
	ToolName   string     // tool messages only: which tool produced Content
	ToolCallID string     `json:",omitempty"`
	ToolError  bool       `json:",omitempty"`
}

// ToolDef is a tool offered to the model. Parameters is a JSON schema.
type ToolDef struct {
	Name        string
	Description string
	Parameters  map[string]any
}

type Request struct {
	Messages        []Message
	Tools           []ToolDef // empty = the model must answer in text
	DisableThinking bool      // skip optional reasoning for mechanical tasks
}

type Usage struct {
	PromptTokens     int
	CompletionTokens int
	CacheReadTokens  int
	CacheWriteTokens int
}

type Response struct {
	Message    Message
	Usage      Usage
	StopReason string
}

type Provider interface {
	Chat(ctx context.Context, req Request) (Response, error)
}

// StringArgs flattens model-produced arguments to the string map the tool
// layer uses. Models send numbers and booleans as real JSON values.
func StringArgs(in map[string]any) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		switch t := v.(type) {
		case string:
			out[k] = t
		case json.Number:
			out[k] = t.String()
		case float64:
			out[k] = strconv.FormatFloat(t, 'f', -1, 64)
		case bool:
			out[k] = strconv.FormatBool(t)
		case nil:
			// absent
		default:
			b, _ := json.Marshal(t)
			out[k] = string(b)
		}
	}
	return out
}

// AnyArgs is the inverse of StringArgs, used when replaying history.
func AnyArgs(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
