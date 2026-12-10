package cloudagent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/types"
)

type fakeModel func(llm.Request) (llm.Response, error)

func (f fakeModel) Chat(_ context.Context, request llm.Request) (llm.Response, error) {
	return f(request)
}

type fakeSandbox struct {
	calls []types.ToolName
}

func (f *fakeSandbox) Prepare(context.Context, string, string, bool) error { return nil }

func (f *fakeSandbox) Execute(_ context.Context, _ string, call types.ToolCall) (ToolResult, error) {
	f.calls = append(f.calls, call.Name)
	if call.Name == types.ToolWrite {
		return ToolResult{}, errors.New("sandbox connection lost after write")
	}
	return ToolResult{Output: "file already exists"}, nil
}

func (f *fakeSandbox) Archive(_ context.Context, _ string, out io.Writer) error {
	_, err := io.WriteString(out, "export")
	return err
}

func TestSessionResumesWithoutReplayingAnUncertainWrite(t *testing.T) {
	dir := t.TempDir()
	sandbox := &fakeSandbox{}
	first := fakeModel(func(llm.Request) (llm.Response, error) {
		response := toolResponse("write", "write_file", map[string]any{"path": "note", "content": "hello"})
		response.Message.ToolCalls = append(response.Message.ToolCalls,
			llm.ToolCall{ID: "second", Name: "write_file", Arguments: map[string]any{"path": "note", "content": "world"}})
		return response, nil
	})
	server, err := NewServer(dir, "test-token", first, sandbox)
	if err != nil {
		t.Fatal(err)
	}
	handler := server.Handler()
	created := doRequest(t, handler, http.MethodPost, "/v1/sessions", `{"prompt":"create note"}`, 202)
	path := created.Header().Get("Location")
	checkpoint := awaitSession(t, server, path, failed)
	if !checkpoint.PendingTool {
		t.Fatal("the write checkpoint was lost")
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}

	next := fakeModel(func(request llm.Request) (llm.Response, error) {
		last := request.Messages[len(request.Messages)-1]
		switch {
		case last.ToolCallID == "second" && last.ToolError && strings.Contains(last.Content, "Skipped"):
			uncertain := request.Messages[len(request.Messages)-2]
			if uncertain.ToolCallID != "write" || !uncertain.ToolError || !strings.Contains(uncertain.Content, "interrupted") {
				return llm.Response{}, errors.New("missing uncertainty for the original write")
			}
			return toolResponse("delegate", "ask_subagent", map[string]any{"task": "find the note"}), nil
		case last.Role == llm.RoleUser && last.Content == "find the note":
			if len(request.Tools) != 3 {
				return llm.Response{}, errors.New("subagent received more than the read-only tools")
			}
			return toolResponse("read", "read_file", map[string]any{"path": "note"}), nil
		case last.ToolCallID == "read":
			return textResponse(last.Content), nil
		case last.ToolCallID == "delegate" && last.Content == "file already exists":
			return textResponse("verified the existing file"), nil
		case last.Role == llm.RoleUser && last.Content == "what happened?":
			return textResponse("the note exists"), nil
		}
		return llm.Response{}, errors.New("unexpected model context")
	})
	server, err = NewServer(dir, "test-token", next, sandbox)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	handler = server.Handler()
	doRequest(t, handler, http.MethodPost, path+"/resume", "", 202)
	session := awaitSession(t, server, path, completed)
	if got := session.Messages[len(session.Messages)-1].Content; got != "verified the existing file" {
		t.Fatalf("answer = %q", got)
	}
	if len(sandbox.calls) != 2 || sandbox.calls[0] != types.ToolWrite || sandbox.calls[1] != types.ToolRead {
		t.Fatalf("unexpected tool calls %v", sandbox.calls)
	}
	doRequest(t, handler, http.MethodPost, path+"/messages", `{"prompt":"what happened?"}`, 202)
	awaitSession(t, server, path, completed)
	result := doRequest(t, handler, http.MethodGet, path+"/workspace", "", 200)
	if result.Body.String() != "export" {
		t.Fatalf("unexpected export: %s", result.Body.String())
	}
}

func TestCompactionPreservesTheFullTranscriptAndToolPair(t *testing.T) {
	s := store{root: t.TempDir()}
	session := Session{ID: "test", Messages: []llm.Message{
		{Role: llm.RoleUser, Content: "update project"},
		{Role: llm.RoleAssistant, Content: strings.Repeat("older context", 4800)},
		toolResponse("recent", "list_dir", nil).Message,
		{Role: llm.RoleTool, ToolCallID: "recent", Content: "README.md"},
	}}
	a := agent{store: s, model: fakeModel(func(req llm.Request) (llm.Response, error) {
		if !strings.Contains(req.Messages[1].Content, "update project") {
			t.Error("compaction dropped the user's task")
		}
		return textResponse("update project, older context summarized"), nil
	})}
	if err := a.compact(context.Background(), &session); err != nil {
		t.Fatal(err)
	}
	saved, err := s.load(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Messages) != 4 || saved.CompactedThrough != 2 || saved.Summary == "" {
		t.Fatalf("unexpected compaction cursor %d, transcript length %d", saved.CompactedThrough, len(saved.Messages))
	}
}

func toolResponse(id, name string, args map[string]any) llm.Response {
	return llm.Response{Message: llm.Message{Role: llm.RoleAssistant,
		ToolCalls: []llm.ToolCall{{ID: id, Name: name, Arguments: args}}}}
}

func textResponse(text string) llm.Response {
	return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: text}}
}

func doRequest(t *testing.T, h http.Handler, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("%s %s: HTTP %d, want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	return w
}

func awaitSession(t *testing.T, server *Server, path, status string) Session {
	t.Helper()
	handler := server.Handler()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		w := doRequest(t, handler, http.MethodGet, path, "", 200)
		var session Session
		if err := json.Unmarshal(w.Body.Bytes(), &session); err != nil {
			t.Fatal(err)
		}
		server.mu.Lock()
		idle := server.active[session.ID] == 0
		server.mu.Unlock()
		if idle && session.Status == status {
			return session
		}
		if idle && session.Status == failed {
			t.Fatalf("session failed: %s", session.Error)
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("session did not reach %s", status)
	return Session{}
}
