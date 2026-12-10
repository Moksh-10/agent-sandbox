package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestClient(url string) *Ollama {
	c := NewOllama(url, "qwen3")
	c.Backoff = time.Millisecond
	c.NumCtx = 4096
	return c
}

func TestChatRequestAndToolCallResponse(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{
			"message": {"role":"assistant","content":"","tool_calls":[
				{"function":{"name":"read_file","arguments":{"path":"a.go","start_line":1000000,"flag":true}}}]},
			"done_reason":"stop","prompt_eval_count":42,"prompt_eval_cached_count":12,"eval_count":7}`))
	}))
	defer srv.Close()

	c := newTestClient(srv.URL)
	think := false
	c.Think = &think
	c.NumPredict = 512
	resp, err := c.Chat(context.Background(), Request{
		Messages: []Message{
			{Role: RoleSystem, Content: "sys"},
			{Role: RoleUser, Content: "go"},
			{Role: RoleAssistant, ToolCalls: []ToolCall{{Name: "list_dir", Arguments: map[string]any{"path": "."}}}},
			{Role: RoleTool, ToolName: "list_dir", Content: "a.go"},
		},
		Tools: []ToolDef{{Name: "read_file", Description: "read", Parameters: map[string]any{"type": "object"}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Request shape.
	if got["model"] != "qwen3" || got["stream"] != false || got["think"] != false {
		t.Fatalf("model, stream or think wrong: %v", got)
	}
	if opts, _ := got["options"].(map[string]any); opts["num_ctx"] != float64(4096) || opts["num_predict"] != float64(512) {
		t.Fatalf("options = %v", got["options"])
	}
	msgs, _ := got["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("want 4 messages, got %d", len(msgs))
	}
	toolMsg := msgs[3].(map[string]any)
	if toolMsg["role"] != "tool" || toolMsg["tool_name"] != "list_dir" {
		t.Fatalf("tool message = %v", toolMsg)
	}
	asst := msgs[2].(map[string]any)
	call := asst["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if call["name"] != "list_dir" || call["arguments"].(map[string]any)["path"] != "." {
		t.Fatalf("assistant tool call = %v", call)
	}
	tools, _ := got["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["type"] != "function" {
		t.Fatalf("tools = %v", got["tools"])
	}

	// Response parsing.
	if len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("tool calls = %v", resp.Message.ToolCalls)
	}
	args := StringArgs(resp.Message.ToolCalls[0].Arguments)
	if args["path"] != "a.go" || args["start_line"] != "1000000" || args["flag"] != "true" {
		t.Fatalf("args = %v (large ints must not become 1e+06)", args)
	}
	if resp.Usage.PromptTokens != 42 || resp.Usage.CompletionTokens != 7 || resp.Usage.CacheReadTokens != 12 {
		t.Fatalf("usage = %+v", resp.Usage)
	}
}

func TestChatOmitsToolsWhenNone(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"final"}}`))
	}))
	defer srv.Close()

	resp, err := newTestClient(srv.URL).Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, present := got["tools"]; present {
		t.Fatalf("tools must be omitted when none are offered: %v", got["tools"])
	}
	if resp.Message.Content != "final" {
		t.Fatalf("content = %q", resp.Message.Content)
	}
}

func TestChatErrors(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		want      string
		wantCalls int32
	}{
		{"model missing", 404, `{"error":"model \"qwen3\" not found, try pulling it first"}`, "ollama pull qwen3", 1},
		{"no tool support", 400, `{"error":"registry.ollama.ai/library/gemma does not support tools"}`, "does not support tool calling", 1},
		{"client error is not retried", 400, `{"error":"bad request"}`, "bad request", 1},
		{"server error is retried", 500, `{"error":"overloaded"}`, "overloaded", 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			_, err := newTestClient(srv.URL).Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "x"}}})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want containing %q", err, tt.want)
			}
			if calls.Load() != tt.wantCalls {
				t.Fatalf("server called %d times, want %d", calls.Load(), tt.wantCalls)
			}
		})
	}
}

func TestChatRecoversFromTransientFailure(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"ok"}}`))
	}))
	defer srv.Close()

	resp, err := newTestClient(srv.URL).Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "x"}}})
	if err != nil || resp.Message.Content != "ok" {
		t.Fatalf("resp=%+v err=%v", resp, err)
	}
}

func TestChatUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()

	c := newTestClient(url)
	c.MaxRetries = 1
	_, err := c.Chat(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: "x"}}})
	if err == nil || !strings.Contains(err.Error(), "ollama serve") {
		t.Fatalf("error should tell the user how to fix it: %v", err)
	}
}

func TestPing(t *testing.T) {
	tests := []struct {
		name    string
		model   string
		tags    string
		wantErr string
	}{
		{"installed with tag suffix", "qwen3", `{"models":[{"name":"qwen3:latest"},{"name":"llama3.1:8b"}]}`, ""},
		{"exact name", "llama3.1:8b", `{"models":[{"name":"llama3.1:8b"}]}`, ""},
		{"not installed", "mistral", `{"models":[{"name":"qwen3:latest"}]}`, "ollama pull mistral"},
		{"prefix is not a match", "qwen", `{"models":[{"name":"qwen3:latest"}]}`, "not installed"},
		{"no models at all", "qwen3", `{"models":[]}`, "not installed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/tags" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				_, _ = w.Write([]byte(tt.tags))
			}))
			defer srv.Close()
			c := newTestClient(srv.URL)
			c.Model = tt.model
			err := c.Ping(context.Background())
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}

	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	if err := newTestClient(url).Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "ollama serve") {
		t.Fatalf("unreachable server: %v", err)
	}
}

func TestChatHonoursContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Drain the body so net/http watches the connection and cancels
		// r.Context() when the client gives up.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := newTestClient(srv.URL).Chat(ctx, Request{Messages: []Message{{Role: RoleUser, Content: "x"}}})
	if err == nil {
		t.Fatal("expected an error")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("context deadline was not honoured")
	}
}

func TestOllamaCanSkipThinkingForOneRequest(t *testing.T) {
	enabled := true
	client := NewOllama("http://localhost:11434", "test")
	client.Think = &enabled

	summary := client.toWire(Request{DisableThinking: true})
	if summary.Think == nil || *summary.Think {
		t.Fatal("summary request should disable thinking")
	}
	coding := client.toWire(Request{})
	if coding.Think == nil || !*coding.Think {
		t.Fatal("coding request should preserve thinking")
	}
}
