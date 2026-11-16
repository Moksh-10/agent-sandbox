package harness

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/types"
)

// gate is a model reply that holds the session open until released, so a test
// can act while a run is genuinely in progress.
type gate struct {
	started chan struct{}
	release chan struct{}
}

func newGate() *gate { return &gate{started: make(chan struct{}, 4), release: make(chan struct{})} }

func (g *gate) reply(text string) func(llm.Request) (llm.Response, error) {
	return func(llm.Request) (llm.Response, error) {
		g.started <- struct{}{}
		<-g.release
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: text}}, nil
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Waking a session that is already running must not start a second loop: two
// loops on one session would interleave tool calls and corrupt its history.
func TestWakingARunningSessionDoesNotStartASecondLoop(t *testing.T) {
	g := newGate()
	e := newEnv(t, g.reply("done"))

	first := make(chan error, 1)
	go func() { first <- e.wake(t) }()
	<-g.started // the first loop is inside its model call
	if !e.r.IsRunning(e.sessID) {
		t.Fatal("IsRunning should be true while the loop runs")
	}

	err := e.r.Wake(context.Background(), e.sessID, ModeOllama)
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second wake = %v, want ErrAlreadyRunning", err)
	}
	if n := len(e.provider.requests); n != 1 {
		t.Fatalf("the second wake reached the model: %d requests", n)
	}

	close(g.release)
	if err := <-first; err != nil {
		t.Fatalf("first run: %v", err)
	}
	if e.r.IsRunning(e.sessID) {
		t.Fatal("the session should be free again after it finishes")
	}
	if n := count(e.events(t), types.EventUserMessage); n != 1 {
		t.Fatalf("history was written twice: %d user messages", n)
	}
	// And the slot is released even when a run fails.
	if err := e.r.Wake(context.Background(), e.sessID, ModeOllama); err != nil {
		t.Fatalf("waking a finished session should be a harmless no-op: %v", err)
	}
}

func TestTheSessionIsFreedWhenARunFails(t *testing.T) {
	e := newEnv(t, func(llm.Request) (llm.Response, error) { return llm.Response{}, errors.New("model down") })
	if err := e.wake(t); err == nil {
		t.Fatal("expected a failure")
	}
	if e.r.IsRunning(e.sessID) {
		t.Fatal("a failed run left the session locked; it could never be resumed")
	}
}

func apiFor(e *testEnv) (*API, *http.ServeMux) {
	api := &API{Runner: e.r, Log: e.r.Log}
	mux := http.NewServeMux()
	api.Mount(mux)
	return api, mux
}

func wakeReq(mux *http.ServeMux, id string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/sessions/"+id+"/wake?mode=ollama", nil))
	return rec
}

func TestWakeEndpointIsIdempotentForARunningSession(t *testing.T) {
	g := newGate()
	e := newEnv(t, g.reply("done"))
	api, mux := apiFor(e)

	if rec := wakeReq(mux, e.sessID); rec.Code != 202 || strings.Contains(rec.Body.String(), "already_running") {
		t.Fatalf("first wake: %d %s", rec.Code, rec.Body.String())
	}
	<-g.started

	rec := wakeReq(mux, e.sessID)
	if rec.Code != 202 || !strings.Contains(rec.Body.String(), `"already_running":true`) {
		t.Fatalf("a repeated wake should succeed and say so: %d %s", rec.Code, rec.Body.String())
	}
	if n := len(e.provider.requests); n != 1 {
		t.Fatalf("repeated wake started another loop: %d model calls", n)
	}
	close(g.release)
	if !api.Wait(5 * time.Second) {
		t.Fatal("the run did not finish")
	}
}

func TestWakeShedsLoadAtTheConcurrentSessionLimit(t *testing.T) {
	g := newGate()
	e := newEnv(t, g.reply("one"))
	e.r.Config.MaxConcurrentSessions = 1
	api, mux := apiFor(e)

	other, _ := e.store.Create(context.Background(), "second task")

	if rec := wakeReq(mux, e.sessID); rec.Code != 202 {
		t.Fatalf("first wake: %d", rec.Code)
	}
	<-g.started

	rec := wakeReq(mux, other.ID)
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "too_many_requests") {
		t.Fatalf("over the limit: %d retry-after=%q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	if api.active.Load() != 1 {
		t.Fatalf("a rejected wake must not hold a slot: active=%d", api.active.Load())
	}

	close(g.release)
	if !api.Wait(5 * time.Second) {
		t.Fatal("the run did not finish")
	}
	waitFor(t, "the slot to be released", func() bool { return api.active.Load() == 0 })

	// With the slot free again, the second session can run.
	e.provider.replies = append(e.provider.replies, say("two"))
	if rec := wakeReq(mux, other.ID); rec.Code != 202 {
		t.Fatalf("wake after capacity freed up: %d %s", rec.Code, rec.Body.String())
	}
	api.Wait(5 * time.Second)
}

func TestConcurrentSessionLimitConfig(t *testing.T) {
	t.Setenv("AGENT_MAX_CONCURRENT_SESSIONS", "0")
	if _, err := ConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "AGENT_MAX_CONCURRENT_SESSIONS") {
		t.Fatalf("zero sessions accepted: %v", err)
	}
	t.Setenv("AGENT_MAX_CONCURRENT_SESSIONS", "7")
	cfg, err := ConfigFromEnv()
	if err != nil || cfg.MaxConcurrentSessions != 7 {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
}
