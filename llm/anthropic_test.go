package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type claudeTransport func(*http.Request) (*http.Response, error)

func (f claudeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAnthropicCacheAndBatchedToolResults(t *testing.T) {
	model := NewAnthropic("model-for-test", "test-key")
	model.HTTP.Transport = claudeTransport(func(r *http.Request) (*http.Response, error) {
		var data claudeRequest
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			t.Fatal(err)
		}
		if r.Header.Get("x-api-key") != "test-key" || data.System != "system\n" ||
			data.CacheControl["type"] != "ephemeral" || len(data.Tools) != 1 {
			t.Fatalf("bad provider request: %#v", data)
		}
		if len(data.Messages) != 3 || data.Messages[2].Role != RoleUser {
			t.Fatalf("bad Claude message grouping: %#v", data.Messages)
		}
		replies := data.Messages[2].Body
		if len(replies) != 2 || replies[0].ToolID != "one" || replies[1].ToolID != "two" || !replies[1].IsError {
			t.Fatalf("bad tool results: %#v", replies)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{
			"content":[{"type":"tool_use","id":"three","name":"read_file","input":{"path":"README.md"}}],
			"stop_reason":"tool_use",
			"usage":{"input_tokens":10,"cache_read_input_tokens":1000,"cache_creation_input_tokens":5}
		}`))}, nil
	})
	response, err := model.Chat(context.Background(), Request{
		Tools: []ToolDef{{Name: "read_file", Parameters: map[string]any{"type": "object"}}},
		Messages: []Message{
			{Role: RoleSystem, Content: "system"},
			{Role: RoleUser, Content: "read the files"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{ID: "one", Name: "read_file"}, {ID: "two", Name: "read_file"}}},
			{Role: RoleTool, ToolCallID: "one", Content: "file one"},
			{Role: RoleTool, ToolCallID: "two", Content: "missing", ToolError: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.Usage.PromptTokens != 1015 || response.Usage.CacheReadTokens != 1000 || response.Usage.CacheWriteTokens != 5 {
		t.Fatalf("bad token usage: %#v", response.Usage)
	}
	if calls := response.Message.ToolCalls; len(calls) != 1 || calls[0].ID != "three" || calls[0].Arguments["path"] != "README.md" {
		t.Fatalf("bad tool calls: %#v", calls)
	}
}
