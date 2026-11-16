package harness

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/types"
)

func ev(seq int, typ string, payload any) types.SessionEvent {
	b, _ := json.Marshal(payload)
	return types.SessionEvent{Seq: seq, Type: typ, Payload: b}
}

func TestReplayRebuildsConversation(t *testing.T) {
	events := []types.SessionEvent{
		ev(1, types.EventHarnessWake, map[string]any{"mode": "ollama"}),
		ev(2, types.EventUserMessage, map[string]string{"text": "fix it"}),
		ev(3, types.EventAssistantMessage, types.AssistantMessage{ToolCalls: []types.ToolCall{
			{ID: "c1", Name: types.ToolRead, Arguments: map[string]string{"path": "a"}},
			{ID: "c2", Name: types.ToolGrep, Arguments: map[string]string{"pattern": "x"}},
		}}),
		ev(4, types.EventToolCall, types.ToolCall{ID: "c1"}),
		ev(5, types.EventSandboxProvision, types.SandboxSlot{SandboxID: "sb"}),
		ev(6, types.EventToolResult, types.ToolResult{CallID: "c1", Name: types.ToolRead, Output: "file body"}),
		ev(7, types.EventToolResult, types.ToolResult{CallID: "c2", Name: types.ToolGrep, Error: "bad regex"}),
		ev(8, types.EventTurnCompleted, nil),
		ev(9, types.EventSessionFailed, map[string]string{"error": "boom"}),
	}
	rep, err := replay(events, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.HasUser || rep.Iterations != 1 || rep.Calls != 2 || rep.Resolved != 2 || len(rep.Pending) != 0 {
		t.Fatalf("summary = %+v", rep)
	}
	roles := []llm.Role{llm.RoleUser, llm.RoleAssistant, llm.RoleTool, llm.RoleTool}
	if len(rep.Messages) != len(roles) {
		t.Fatalf("messages = %+v", rep.Messages)
	}
	for i, m := range rep.Messages {
		if m.Role != roles[i] {
			t.Fatalf("message %d role = %s, want %s", i, m.Role, roles[i])
		}
	}
	if got := rep.Messages[3].Content; got != "error: bad regex" {
		t.Fatalf("error result text = %q", got)
	}
	if rep.Messages[1].ToolCalls[0].Arguments["path"] != "a" {
		t.Fatalf("assistant tool call args lost: %+v", rep.Messages[1].ToolCalls)
	}
}

func TestReplayReportsPendingCalls(t *testing.T) {
	events := []types.SessionEvent{
		ev(1, types.EventUserMessage, map[string]string{"text": "go"}),
		ev(2, types.EventAssistantMessage, types.AssistantMessage{ToolCalls: []types.ToolCall{
			{ID: "c1", Name: types.ToolRead}, {ID: "c2", Name: types.ToolRead}, {ID: "c3", Name: types.ToolRead},
		}}),
		ev(3, types.EventToolResult, types.ToolResult{CallID: "c2", Name: types.ToolRead, Output: "x"}),
	}
	rep, err := replay(events, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Pending) != 2 || rep.Pending[0].ID != "c1" || rep.Pending[1].ID != "c3" {
		t.Fatalf("pending = %+v", rep.Pending)
	}
}

func TestReplayIgnoresResultsForUnknownCalls(t *testing.T) {
	events := []types.SessionEvent{
		ev(1, types.EventUserMessage, map[string]string{"text": "go"}),
		ev(2, types.EventToolResult, types.ToolResult{CallID: "ghost", Name: types.ToolRead, Output: "x"}),
	}
	rep, err := replay(events, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Messages) != 1 || rep.Resolved != 0 {
		t.Fatalf("orphan result leaked into context: %+v", rep)
	}
}

func TestReplayRejectsCorruptEvents(t *testing.T) {
	bad := types.SessionEvent{Seq: 4, Type: types.EventAssistantMessage, Payload: json.RawMessage(`{not json`)}
	if _, err := replay([]types.SessionEvent{bad}, 1000); err == nil || !strings.Contains(err.Error(), "event 4") {
		t.Fatalf("err = %v", err)
	}
}

func TestResultTextTruncatesAndFormats(t *testing.T) {
	if got := resultText(types.ToolResult{}, 100); got != "(no output)" {
		t.Fatalf("empty = %q", got)
	}
	if got := resultText(types.ToolResult{Output: "out\n", Error: "exit status 1"}, 100); got != "out\nerror: exit status 1" {
		t.Fatalf("combined = %q", got)
	}
	long := types.ToolResult{Output: strings.Repeat("x", 5000)}
	if got := resultText(long, 400); len(got) > 500 || !strings.Contains(got, "truncated") {
		t.Fatalf("not truncated: %d bytes", len(got))
	}
}

func TestConfigValidation(t *testing.T) {
	t.Setenv("AGENT_MODE", "gpt")
	if _, err := ConfigFromEnv(); err == nil {
		t.Fatal("bad mode accepted")
	}
	t.Setenv("AGENT_MODE", "ollama")
	t.Setenv("AGENT_MAX_ITERATIONS", "abc")
	if _, err := ConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "AGENT_MAX_ITERATIONS") {
		t.Fatalf("err = %v", err)
	}
	t.Setenv("AGENT_MAX_ITERATIONS", "0")
	if _, err := ConfigFromEnv(); err == nil {
		t.Fatal("zero iterations accepted")
	}
	t.Setenv("AGENT_MAX_ITERATIONS", "10")
	cfg, err := ConfigFromEnv()
	if err != nil || cfg.Mode != ModeOllama || cfg.MaxIterations != 10 {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
}
