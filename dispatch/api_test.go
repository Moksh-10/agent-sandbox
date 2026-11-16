package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/types"
)

func newTestAPI(ttl time.Duration) (*API, *http.ServeMux) {
	reg := NewRegistry(ttl)
	d := NewDispatcher()
	a := &API{
		Registry: reg, Dispatcher: d,
		Hands:  NewHands(d, 2*time.Second),
		Picker: &PickFromRegistry{Reg: reg},
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	mux := http.NewServeMux()
	a.Mount(mux)
	return a, mux
}

func execute(mux *http.ServeMux, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/hands/execute", bytes.NewReader(b)))
	return rec
}

func TestExecuteFailsFastForAnUnknownWorker(t *testing.T) {
	_, mux := newTestAPI(time.Minute)
	start := time.Now()
	rec := execute(mux, map[string]any{
		"worker_id": "ghost", "call": types.ToolCall{ID: "c1", Name: types.ToolRead},
	})
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "ghost") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if time.Since(start) > time.Second {
		t.Fatal("an unknown worker must be refused immediately, not after the execute timeout")
	}
}

func TestExecuteRefusesAWorkerThatStoppedHeartbeating(t *testing.T) {
	a, mux := newTestAPI(30 * time.Millisecond)
	_ = a.Registry.Register(context.Background(), types.SandboxWorker{ID: "w1"})
	time.Sleep(60 * time.Millisecond)
	rec := execute(mux, map[string]any{"worker_id": "w1", "call": types.ToolCall{ID: "c1", Name: types.ToolRead}})
	if rec.Code != 404 {
		t.Fatalf("stale worker accepted work: %d", rec.Code)
	}
}

func TestExecuteValidatesTheCall(t *testing.T) {
	a, mux := newTestAPI(time.Minute)
	_ = a.Registry.Register(context.Background(), types.SandboxWorker{ID: "w1"})
	for name, call := range map[string]types.ToolCall{
		"missing id":   {Name: types.ToolRead},
		"missing name": {ID: "c1"},
	} {
		if rec := execute(mux, map[string]any{"worker_id": "w1", "call": call}); rec.Code != 400 {
			t.Errorf("%s: status %d, want 400", name, rec.Code)
		}
	}
}

func TestExecuteRoundTripThroughAPollingWorker(t *testing.T) {
	a, mux := newTestAPI(time.Minute)
	_ = a.Registry.Register(context.Background(), types.SandboxWorker{ID: "w1"})

	// Play the worker: take the queued call and post its result.
	go func() {
		call, ok := a.Dispatcher.Next(context.Background(), "w1")
		if !ok {
			return
		}
		a.Dispatcher.Complete(types.ToolResult{CallID: call.ID, Name: call.Name, Output: "from worker"})
	}()

	rec := execute(mux, map[string]any{"worker_id": "w1", "call": types.ToolCall{ID: "c1", Name: types.ToolRead}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "from worker") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// Two callers sharing a call id would steal each other's results, so the second
// is refused while the first is still in flight.
func TestDuplicateInFlightCallIDIsRejected(t *testing.T) {
	a, mux := newTestAPI(time.Minute)
	_ = a.Registry.Register(context.Background(), types.SandboxWorker{ID: "w1"})
	call := types.ToolCall{ID: "same", Name: types.ToolRead}

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- execute(mux, map[string]any{"worker_id": "w1", "call": call}) }()
	for !a.Dispatcher.isWaiting("same") {
		time.Sleep(2 * time.Millisecond)
	}

	if rec := execute(mux, map[string]any{"worker_id": "w1", "call": call}); rec.Code != 409 {
		t.Fatalf("duplicate in-flight id: status %d, want 409", rec.Code)
	}

	// The original is unharmed and still gets its result.
	a.Dispatcher.Complete(types.ToolResult{CallID: "same", Name: types.ToolRead, Output: "original"})
	if rec := <-first; rec.Code != 200 || !strings.Contains(rec.Body.String(), "original") {
		t.Fatalf("original call: %d %s", rec.Code, rec.Body.String())
	}
	// Once finished, the id can be used again.
	go func() {
		c, _ := a.Dispatcher.Next(context.Background(), "w1")
		a.Dispatcher.Complete(types.ToolResult{CallID: c.ID, Output: "again"})
	}()
	// Drain the first call that is still queued for the worker.
	if rec := execute(mux, map[string]any{"worker_id": "w1", "call": call}); rec.Code != 200 && rec.Code != 502 {
		t.Fatalf("reuse after completion: %d", rec.Code)
	}
}

func TestRegistryHealthy(t *testing.T) {
	r := NewRegistry(40 * time.Millisecond)
	if r.Healthy("nope") {
		t.Fatal("unknown worker reported healthy")
	}
	_ = r.Register(context.Background(), types.SandboxWorker{ID: "w"})
	if !r.Healthy("w") {
		t.Fatal("fresh worker not healthy")
	}
	time.Sleep(70 * time.Millisecond)
	if r.Healthy("w") {
		t.Fatal("worker without heartbeats still healthy")
	}
	_ = r.Heartbeat(context.Background(), "w")
	if !r.Healthy("w") {
		t.Fatal("heartbeat should revive the worker")
	}
}
