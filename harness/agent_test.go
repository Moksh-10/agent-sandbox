package harness

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/types"
)

func TestAgentRunsToolsThenAnswers(t *testing.T) {
	e := newEnv(t,
		use(call("read_file", map[string]any{"path": "hello.txt"})),
		say("The file says hello."),
	)
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}

	s := e.session(t)
	if s.Status != types.SessionCompleted || s.FinalMessage != "The file says hello." {
		t.Fatalf("session = %+v", s)
	}
	if s.Completed != 1 {
		t.Fatalf("completed tools = %d, want 1", s.Completed)
	}

	// The second model call must have seen the tool output.
	second := e.provider.requests[1].Messages
	last := second[len(second)-1]
	if last.Role != llm.RoleTool || last.ToolName != "read_file" || !strings.Contains(last.Content, "hello world") {
		t.Fatalf("tool result not fed back: %+v", last)
	}
	// Tools are offered on every normal step.
	if len(e.provider.requests[0].Tools) == 0 {
		t.Fatal("first request carried no tools")
	}

	got := strings.Join(eventTypes(e.events(t)), ",")
	want := "harness.wake,user.message,assistant.message,tool.call,sandbox.provisioned,tool.result,turn.completed,assistant.message,session.completed"
	if got != want {
		t.Fatalf("event order\n got: %s\nwant: %s", got, want)
	}
	if e.hands.allocs != 1 || e.hands.releases != 1 {
		t.Fatalf("sandbox allocs=%d releases=%d", e.hands.allocs, e.hands.releases)
	}
}

func TestSandboxIsOnlyProvisionedWhenNeeded(t *testing.T) {
	e := newEnv(t, say("2+2 is 4."))
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	if e.hands.allocs != 0 {
		t.Fatalf("a session that never used tools provisioned %d sandboxes", e.hands.allocs)
	}
	if e.session(t).Status != types.SessionCompleted {
		t.Fatal("session should complete")
	}
}

func TestInvalidCallsBecomeErrorsTheModelCanFix(t *testing.T) {
	e := newEnv(t,
		use(call("read_file", map[string]any{}), call("delete_everything", map[string]any{})),
		use(call("read_file", map[string]any{"path": "hello.txt"})),
		say("done"),
	)
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}

	msgs := e.provider.requests[1].Messages
	var toolMsgs []llm.Message
	for _, m := range msgs {
		if m.Role == llm.RoleTool {
			toolMsgs = append(toolMsgs, m)
		}
	}
	if len(toolMsgs) != 2 ||
		!strings.Contains(toolMsgs[0].Content, `missing required argument "path"`) ||
		!strings.Contains(toolMsgs[1].Content, "unknown tool") {
		t.Fatalf("model should see actionable errors, got %+v", toolMsgs)
	}
	if len(e.hands.executed) != 1 {
		t.Fatalf("invalid calls reached the sandbox: executed %d", len(e.hands.executed))
	}
	if e.session(t).Status != types.SessionCompleted {
		t.Fatal("run should recover and complete")
	}
}

func TestRepeatedIdenticalCallsAreBlocked(t *testing.T) {
	same := call("list_dir", map[string]any{"path": "."})
	e := newEnv(t, use(same), use(same), use(same), use(same), say("giving up"))
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	if n := len(e.hands.executed); n != repeatLimit-1 {
		t.Fatalf("sandbox ran the repeated call %d times, want %d", n, repeatLimit-1)
	}
	var blocked int
	for _, ev := range e.events(t) {
		if ev.Type != types.EventToolResult {
			continue
		}
		var res types.ToolResult
		_ = json.Unmarshal(ev.Payload, &res)
		if strings.Contains(res.Error, "exact call") {
			blocked++
		}
	}
	if blocked != 2 {
		t.Fatalf("blocked results = %d, want 2", blocked)
	}
}

func TestToolsPerTurnCap(t *testing.T) {
	e := newEnv(t, use(
		call("list_dir", map[string]any{"path": "."}),
		call("read_file", map[string]any{"path": "hello.txt"}),
		call("grep", map[string]any{"pattern": "hello"}),
	), say("ok"))
	e.r.Config.MaxToolsPerTurn = 2
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	if len(e.hands.executed) != 2 {
		t.Fatalf("executed %d calls, want 2", len(e.hands.executed))
	}
	last := e.provider.requests[1].Messages
	if got := last[len(last)-1].Content; !strings.Contains(got, "too many tool calls") {
		t.Fatalf("third result = %q", got)
	}
}

func TestBudgetExhaustionForcesAWrapUp(t *testing.T) {
	step := func(i int) func(llm.Request) (llm.Response, error) {
		return use(call("list_dir", map[string]any{"path": strings.Repeat("d", i+1)}))
	}
	e := newEnv(t, step(0), step(1), say("Here is where I got to."))
	e.r.Config.MaxIterations = 2
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}

	final := e.provider.requests[2]
	if len(final.Tools) != 0 {
		t.Fatal("wrap-up call must not offer tools")
	}
	lastMsg := final.Messages[len(final.Messages)-1]
	if lastMsg.Role != llm.RoleUser || !strings.Contains(lastMsg.Content, "all 2 steps") {
		t.Fatalf("wrap-up instruction missing: %+v", lastMsg)
	}
	s := e.session(t)
	if s.Status != types.SessionCompleted || s.FinalMessage != "Here is where I got to." {
		t.Fatalf("session = %+v", s)
	}
	var done types.SessionEvent
	for _, ev := range e.events(t) {
		if ev.Type == types.EventSessionCompleted {
			done = ev
		}
	}
	if !strings.Contains(string(done.Payload), `"budget_exhausted":true`) {
		t.Fatalf("completion payload = %s", done.Payload)
	}
}

func TestLostSandboxIsReplacedAndModelSeesTheError(t *testing.T) {
	e := newEnv(t,
		use(call("list_dir", map[string]any{"path": "."})),
		use(call("read_file", map[string]any{"path": "hello.txt"})),
		say("recovered"),
	)
	e.hands.exec = func(n int, c types.ToolCall) (types.ToolResult, error) {
		if n == 1 {
			return types.ToolResult{}, errors.New("worker went away")
		}
		out, errMsg := "ok:"+string(c.Name), ""
		return types.ToolResult{CallID: c.ID, Name: c.Name, Output: out, Error: errMsg}, nil
	}
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}

	evs := e.events(t)
	if count(evs, types.EventSandboxLost) != 1 || count(evs, types.EventSandboxProvision) != 2 {
		t.Fatalf("want 1 lost + 2 provisioned, got %v", eventTypes(evs))
	}
	if e.hands.allocs != 2 || e.hands.releases != 2 {
		t.Fatalf("allocs=%d releases=%d, want 2/2", e.hands.allocs, e.hands.releases)
	}
	second := e.provider.requests[1].Messages
	if got := second[len(second)-1].Content; !strings.Contains(got, "did not respond") {
		t.Fatalf("model should be told the sandbox failed: %q", got)
	}
	if e.session(t).Status != types.SessionCompleted {
		t.Fatal("run should complete after recovering")
	}
}

func TestResumeFinishesUnansweredToolCalls(t *testing.T) {
	e := newEnv(t, say("resumed and done"))
	ctx := context.Background()
	// A previous harness recorded a model reply asking for a tool, then died.
	emit := func(typ string, payload any) {
		if err := e.r.Sessions.Emit(ctx, e.sessID, typ, payload); err != nil {
			t.Fatal(err)
		}
	}
	emit(types.EventUserMessage, map[string]string{"text": "do the thing"})
	emit(types.EventAssistantMessage, types.AssistantMessage{
		Content: "reading",
		ToolCalls: []types.ToolCall{{
			ID: "old-c001", SessionID: e.sessID, Name: types.ToolRead, Arguments: map[string]string{"path": "hello.txt"},
		}},
	})
	emit(types.EventToolCall, types.ToolCall{ID: "old-c001"})

	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}

	if len(e.hands.executed) != 1 || e.hands.executed[0].ID != "old-c001" {
		t.Fatalf("pending call not re-run: %+v", e.hands.executed)
	}
	var roles []llm.Role
	for _, m := range e.provider.requests[0].Messages {
		roles = append(roles, m.Role)
	}
	want := []llm.Role{llm.RoleSystem, llm.RoleUser, llm.RoleAssistant, llm.RoleTool}
	if len(roles) != len(want) {
		t.Fatalf("roles = %v, want %v", roles, want)
	}
	for i := range want {
		if roles[i] != want[i] {
			t.Fatalf("roles = %v, want %v", roles, want)
		}
	}
	if got := e.provider.requests[0].Messages[3].Content; !strings.Contains(got, "hello world") {
		t.Fatalf("resumed tool result = %q", got)
	}
	// The user's message was already in the log; it must not be duplicated.
	if n := count(e.events(t), types.EventUserMessage); n != 1 {
		t.Fatalf("user.message recorded %d times", n)
	}
	if e.session(t).FinalMessage != "resumed and done" {
		t.Fatal("session did not finish")
	}
}

func TestRewakeOfCompletedSessionDoesNothing(t *testing.T) {
	e := newEnv(t, say("first"))
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	before := len(e.events(t))
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}
	if len(e.events(t)) != before || len(e.provider.requests) != 1 {
		t.Fatal("completed session was re-run")
	}
}

func TestModelFailureFailsTheSession(t *testing.T) {
	e := newEnv(t, func(llm.Request) (llm.Response, error) { return llm.Response{}, errors.New("ollama not reachable") })
	if err := e.wake(t); err == nil {
		t.Fatal("expected an error")
	}
	s := e.session(t)
	if s.Status != types.SessionFailed || !strings.Contains(s.ErrorMessage, "ollama not reachable") {
		t.Fatalf("session = %+v", s)
	}
	if count(e.events(t), types.EventSessionFailed) != 1 {
		t.Fatal("failure not recorded in the log")
	}
}

func TestEmptyRepliesFailAfterOneNudge(t *testing.T) {
	e := newEnv(t, say(""), say("  "))
	err := e.wake(t)
	if !errors.Is(err, llm.ErrEmptyResponse) {
		t.Fatalf("err = %v", err)
	}
	if n := count(e.events(t), types.EventUserMessage); n != 2 {
		t.Fatalf("want original + one nudge, got %d user messages", n)
	}
}

func TestFailedSessionCanBeResumed(t *testing.T) {
	e := newEnv(t,
		use(call("list_dir", map[string]any{})),
		func(llm.Request) (llm.Response, error) { return llm.Response{}, errors.New("model crashed") },
		say("second attempt works"),
	)
	if err := e.wake(t); err == nil {
		t.Fatal("first wake should fail")
	}
	if err := e.wake(t); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	s := e.session(t)
	if s.Status != types.SessionCompleted || s.ErrorMessage != "" {
		t.Fatalf("session = %+v", s)
	}
	// The resumed run must have seen the earlier tool exchange.
	var sawTool bool
	for _, m := range e.provider.requests[2].Messages {
		if m.Role == llm.RoleTool {
			sawTool = true
		}
	}
	if !sawTool {
		t.Fatal("history from before the failure was lost")
	}
}

// End to end: real Ollama client over HTTP, real worker tools, real session store.
func TestAgentOverOllamaWire(t *testing.T) {
	replies := []string{
		`{"message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"write_file","arguments":{"path":"out/note.txt","content":"written by the agent"}}}]}}`,
		`{"message":{"role":"assistant","content":"Created out/note.txt."}}`,
	}
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		_, _ = w.Write([]byte(replies[len(bodies)-1]))
	}))
	defer srv.Close()

	e := newEnv(t)
	e.r.Provider = llm.NewOllama(srv.URL, "qwen3")
	if err := e.wake(t); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(e.hands.workspace, "out", "note.txt"))
	if err != nil || string(data) != "written by the agent" {
		t.Fatalf("file = %q err=%v", data, err)
	}
	if s := e.session(t); s.FinalMessage != "Created out/note.txt." {
		t.Fatalf("final = %q", s.FinalMessage)
	}
	// Second request carries the assistant tool call and the tool result back.
	msgs := bodies[1]["messages"].([]any)
	if len(msgs) != 4 {
		t.Fatalf("second request has %d messages, want system+user+assistant+tool", len(msgs))
	}
	if tm := msgs[3].(map[string]any); tm["role"] != "tool" || tm["tool_name"] != "write_file" {
		t.Fatalf("tool message = %v", tm)
	}
}

func TestMockModeStillRuns(t *testing.T) {
	e := newEnv(t)
	if err := e.r.Wake(context.Background(), e.sessID, ModeMock); err != nil {
		t.Fatal(err)
	}
	s := e.session(t)
	if s.Status != types.SessionCompleted || s.Completed != s.TotalTools || s.TotalTools != 28 {
		t.Fatalf("mock session = %+v", s)
	}
	if len(e.provider.requests) != 0 {
		t.Fatal("mock mode must not call a model")
	}
}

func TestUnknownModeIsRejected(t *testing.T) {
	e := newEnv(t)
	if err := e.r.Wake(context.Background(), e.sessID, "gpt"); err == nil {
		t.Fatal("expected error")
	}
}
