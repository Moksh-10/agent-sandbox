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

func (f *fakeSandbox) Prepare(context.Context, string, string, string, bool) error { return nil }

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
		idle := server.active[session.ID].kind == 0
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

type unavailableSandbox struct{ fakeSandbox }

func (unavailableSandbox) Ping(context.Context) error {
	return errors.New("sandbox image unavailable")
}

func TestReadinessReportsUnavailableSandbox(t *testing.T) {
	server, err := NewServer(t.TempDir(), "test-token", nil, &unavailableSandbox{})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	handler := server.Handler()
	doRequest(t, handler, http.MethodGet, "/healthz", "", 204)
	response := doRequest(t, handler, http.MethodGet, "/readyz", "", 503)
	if !strings.Contains(response.Body.String(), "sandbox image unavailable") {
		t.Fatalf("missing readiness failure: %s", response.Body.String())
	}
}

func TestCompleteOllamaToolCallsSurviveAnOutputLimit(t *testing.T) {
	sandbox := &fakeSandbox{}
	model := fakeModel(func(request llm.Request) (llm.Response, error) {
		last := request.Messages[len(request.Messages)-1]
		if last.Role == llm.RoleUser {
			response := toolResponse("", "read_file", map[string]any{"path": "note"})
			response.StopReason = "length"
			return response, nil
		}
		calls := request.Messages[len(request.Messages)-2].ToolCalls
		if last.ToolCallID == "" || len(calls) != 1 || calls[0].ID != last.ToolCallID {
			return llm.Response{}, errors.New("tool call and result lack a matching ID")
		}
		return textResponse("verified"), nil
	})
	server, err := NewServer(t.TempDir(), "test-token", model, sandbox)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	created := doRequest(t, server.Handler(), http.MethodPost, "/v1/sessions", `{"prompt":"read note"}`, 202)
	awaitSession(t, server, created.Header().Get("Location"), completed)
}

type cancelableModel struct {
	started chan struct{}
}

func (m cancelableModel) Chat(ctx context.Context, _ llm.Request) (llm.Response, error) {
	select {
	case <-m.started:
		return textResponse("resumed"), nil
	default:
		close(m.started)
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
}

func TestCancelAndResumeRunningSession(t *testing.T) {
	model := cancelableModel{started: make(chan struct{})}
	server, err := NewServer(t.TempDir(), "test-token", model, &fakeSandbox{})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	handler := server.Handler()
	created := doRequest(t, handler, http.MethodPost, "/v1/sessions", `{"prompt":"check the repo"}`, 202)
	path := created.Header().Get("Location")
	select {
	case <-model.started:
	case <-time.After(time.Second):
		t.Fatal("model did not start")
	}

	active := doRequest(t, handler, http.MethodGet, path, "", 200)
	var progress Session
	if err := json.Unmarshal(active.Body.Bytes(), &progress); err != nil {
		t.Fatal(err)
	}
	if progress.Phase != "waiting_for_model" || progress.UpdatedAt == nil {
		t.Fatalf("missing checkpoint progress: %s", active.Body.String())
	}
	doRequest(t, handler, http.MethodPost, path+"/cancel", "", 202)
	session := awaitSession(t, server, path, canceled)
	if len(session.Messages) != 1 || session.Error != "" || !session.WorkspaceReady {
		t.Fatalf("unexpected canceled session: %+v", session)
	}
	doRequest(t, handler, http.MethodPost, path+"/cancel", "", 409)
	doRequest(t, handler, http.MethodPost, path+"/resume", "", 202)
	session = awaitSession(t, server, path, completed)
	if len(session.Messages) != 2 || session.Messages[1].Content != "resumed" {
		t.Fatalf("unexpected resumed session: %+v", session)
	}
}

type smallContextModel struct{ fakeModel }

func (smallContextModel) ContextWindow() int { return 4096 }

func TestCompactionUsesModelContextAndRetainsTheOriginalTask(t *testing.T) {
	session := Session{ID: "test", Messages: []llm.Message{
		{Role: llm.RoleUser, Content: "Task wording that must be preserved."},
		toolResponse("read", "read_file", nil).Message,
		{Role: llm.RoleTool, ToolCallID: "read", Content: strings.Repeat("source", 1600)},
	}}
	a := agent{store: store{root: t.TempDir()}, model: smallContextModel{fakeModel(func(req llm.Request) (llm.Response, error) {
		if len(req.Messages[1].Content) >= len(session.Messages[2].Content) {
			t.Error("compaction sent the oversized tool response intact")
		}
		return textResponse("One file was read."), nil
	})}}
	if err := a.compact(context.Background(), &session); err != nil {
		t.Fatal(err)
	}
	if session.CompactedThrough != len(session.Messages) {
		t.Fatal("oversized tool batch was not compacted")
	}
	messages := conversation(&session)
	if len(messages) != 2 || !strings.Contains(messages[1].Content, session.Messages[0].Content) {
		t.Fatalf("original task was not preserved: %v", messages)
	}
}

func TestAgentGetsOneChanceToRepairARejectedToolCall(t *testing.T) {
	model := fakeModel(func(request llm.Request) (llm.Response, error) {
		last := request.Messages[len(request.Messages)-1]
		switch {
		case last.Role == llm.RoleUser:
			return toolResponse("invalid", "read_file", nil), nil
		case last.ToolCallID == "invalid" && strings.Contains(request.Messages[0].Content, "latest tool call failed"):
			return toolResponse("corrected", "read_file", map[string]any{"path": "note"}), nil
		case last.ToolCallID == "invalid":
			return textResponse("I would fix the call."), nil
		case last.ToolCallID == "corrected":
			return textResponse("I read the file."), nil
		default:
			return llm.Response{}, errors.New("unexpected model request")
		}
	})
	sandbox := &fakeSandbox{}
	server, err := NewServer(t.TempDir(), "test-token", model, sandbox)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	created := doRequest(t, server.Handler(), http.MethodPost, "/v1/sessions", `{"prompt":"read note"}`, 202)
	session := awaitSession(t, server, created.Header().Get("Location"), completed)
	if len(sandbox.calls) != 1 || session.Messages[len(session.Messages)-1].Content != "I read the file." {
		t.Fatalf("agent did not execute the corrected tool call: %v", session.Messages)
	}
}

func TestCreateSessionPinsAFullRepositoryCommit(t *testing.T) {
	model := fakeModel(func(llm.Request) (llm.Response, error) { return textResponse("ready"), nil })
	server, err := NewServer(t.TempDir(), "test-token", model, &fakeSandbox{})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	handler := server.Handler()
	doRequest(t, handler, http.MethodPost, "/v1/sessions",
		`{"prompt":"inspect","repository":"https://github.com/sympy/sympy","base_commit":"main"}`, 400)
	doRequest(t, handler, http.MethodPost, "/v1/sessions",
		`{"prompt":"inspect","base_commit":"ABCDEF1234567890ABCDEF1234567890ABCDEF12"}`, 400)
	created := doRequest(t, handler, http.MethodPost, "/v1/sessions",
		`{"prompt":"inspect","repository":"https://github.com/sympy/sympy","base_commit":"ABCDEF1234567890ABCDEF1234567890ABCDEF12"}`, 202)
	session := awaitSession(t, server, created.Header().Get("Location"), completed)
	if session.BaseCommit != "abcdef1234567890abcdef1234567890abcdef12" {
		t.Fatalf("unexpected checkout revision: %q", session.BaseCommit)
	}
}

func TestSessionPollWaitsForWorkerReleaseBeforeReportingCompletion(t *testing.T) {
	server, err := NewServer(t.TempDir(), "test-token", nil, &fakeSandbox{})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	id := "81f6669d-f0b4-4a72-8de9-e1d2c805a040"
	session := Session{ID: id, Status: completed, WorkspaceReady: true}
	if err := server.agent.store.save(&session); err != nil {
		t.Fatal(err)
	}
	server.active[id] = operation{kind: agentRun}

	handler := server.Handler()
	path := "/v1/sessions/" + id
	response := doRequest(t, handler, http.MethodGet, path, "", 200)
	if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	if session.Status != running {
		t.Fatalf("reported %q while the worker still owns the session", session.Status)
	}
	doRequest(t, handler, http.MethodGet, path+"/workspace", "", 409)

	delete(server.active, id)
	response = doRequest(t, handler, http.MethodGet, path, "", 200)
	if err := json.Unmarshal(response.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	if session.Status != completed {
		t.Fatalf("reported %q after the worker released the session", session.Status)
	}
	doRequest(t, handler, http.MethodGet, path+"/workspace", "", 200)
}
