package harness

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/session"
	"github.com/Moksh-10/agent-sandbox/types"
	"github.com/Moksh-10/agent-sandbox/worker"
)

// memSessions backs the Sessions port with the real session store.
type memSessions struct{ st *session.Store }

func (m memSessions) Get(ctx context.Context, id string) (types.Session, error) {
	return m.st.Get(ctx, id)
}
func (m memSessions) GetEvents(ctx context.Context, id string, after int) ([]types.SessionEvent, error) {
	return m.st.GetEvents(ctx, id, after, 0)
}
func (m memSessions) Emit(ctx context.Context, id, typ string, payload any) error {
	_, err := m.st.Emit(ctx, id, typ, payload)
	return err
}
func (m memSessions) PutMeta(ctx context.Context, id string, meta types.Session) error {
	return m.st.Patch(ctx, id, func(s *types.Session) {
		s.Status, s.SandboxID, s.SandboxURL = meta.Status, meta.SandboxID, meta.SandboxURL
		s.TotalTools, s.Completed = meta.TotalTools, meta.Completed
		s.ErrorMessage, s.FinalMessage = meta.ErrorMessage, meta.FinalMessage
	})
}

// fakeHands runs tools with the real worker code in a temp workspace.
type fakeHands struct {
	workspace string
	// exec overrides execution; nil means worker.RunTool.
	exec func(n int, call types.ToolCall) (types.ToolResult, error)

	mu       sync.Mutex
	allocs   int
	releases int
	executed []types.ToolCall
	n        atomic.Int32
}

func (h *fakeHands) Allocate(_ context.Context, sessionID string) (types.SandboxSlot, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.allocs++
	return types.SandboxSlot{SandboxID: "sb-test", SessionID: sessionID}, nil
}

func (h *fakeHands) Release(context.Context, types.SandboxSlot) {
	h.mu.Lock()
	h.releases++
	h.mu.Unlock()
}

func (h *fakeHands) Execute(_ context.Context, _ string, call types.ToolCall) (types.ToolResult, error) {
	n := int(h.n.Add(1))
	h.mu.Lock()
	h.executed = append(h.executed, call)
	h.mu.Unlock()
	if h.exec != nil {
		return h.exec(n, call)
	}
	out, errMsg := worker.RunTool(h.workspace, call)
	return types.ToolResult{CallID: call.ID, Name: call.Name, Output: out, Error: errMsg}, nil
}

// scripted is a Provider that replays prepared replies and records requests.
type scripted struct {
	mu       sync.Mutex
	replies  []func(req llm.Request) (llm.Response, error)
	requests []llm.Request
}

func (s *scripted) Chat(_ context.Context, req llm.Request) (llm.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := len(s.requests)
	s.requests = append(s.requests, req)
	if i >= len(s.replies) {
		return llm.Response{}, errors.New("scripted provider ran out of replies")
	}
	return s.replies[i](req)
}

func say(text string) func(llm.Request) (llm.Response, error) {
	return func(llm.Request) (llm.Response, error) {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: text}}, nil
	}
}

func call(name string, args map[string]any) llm.ToolCall {
	return llm.ToolCall{Name: name, Arguments: args}
}

func use(calls ...llm.ToolCall) func(llm.Request) (llm.Response, error) {
	return func(llm.Request) (llm.Response, error) {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}}, nil
	}
}

type testEnv struct {
	r        *Runner
	store    *session.Store
	hands    *fakeHands
	provider *scripted
	sessID   string
}

func newEnv(t *testing.T, replies ...func(llm.Request) (llm.Response, error)) *testEnv {
	t.Helper()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "hello.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := session.NewStore()
	sess, err := store.Create(context.Background(), "do the thing")
	if err != nil {
		t.Fatal(err)
	}
	hands := &fakeHands{workspace: ws}
	prov := &scripted{replies: replies}
	cfg := defaultConfig()
	return &testEnv{
		r: &Runner{
			Sessions: memSessions{store}, Hands: hands, Provider: prov, Config: cfg,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
		store: store, hands: hands, provider: prov, sessID: sess.ID,
	}
}

func (e *testEnv) wake(t *testing.T) error {
	t.Helper()
	return e.r.Wake(context.Background(), e.sessID, ModeOllama)
}

func (e *testEnv) session(t *testing.T) types.Session {
	t.Helper()
	s, err := e.store.Get(context.Background(), e.sessID)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *testEnv) events(t *testing.T) []types.SessionEvent {
	t.Helper()
	evs, err := e.store.GetEvents(context.Background(), e.sessID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func eventTypes(evs []types.SessionEvent) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.Type
	}
	return out
}

func count(evs []types.SessionEvent, typ string) int {
	n := 0
	for _, e := range evs {
		if e.Type == typ {
			n++
		}
	}
	return n
}
