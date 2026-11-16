package worker

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Moksh-10/agent-sandbox/retry"
	"github.com/Moksh-10/agent-sandbox/types"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type fakeClock struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (f *fakeClock) sleep(_ context.Context, d time.Duration) error {
	f.mu.Lock()
	f.delays = append(f.delays, d)
	f.mu.Unlock()
	return nil
}

func (f *fakeClock) got() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.delays...)
}

func newPoller(url string, clock *fakeClock) *Poller {
	p := &Poller{
		ControlURL: url, Meta: types.SandboxWorker{ID: "w1"}, Workspace: "", Concurrency: 2, Log: quiet,
		Backoff:  retry.Policy{Base: 10 * time.Millisecond, Max: 40 * time.Millisecond, Sleep: clock.sleep},
		Delivery: retry.Policy{MaxAttempts: 4, Base: time.Millisecond, Max: 2 * time.Millisecond, Sleep: clock.sleep},
	}
	p.defaults()
	return p
}

func TestDeliveryRetriesTransientFailures(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()

	p := newPoller(srv.URL, &fakeClock{})
	if err := p.deliver(types.ToolResult{CallID: "c1", Name: types.ToolRead}); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
}

func TestDeliveryStatusHandling(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		wantErr   bool
		wantCalls int32
	}{
		{"ok", 200, false, 1},
		{"410 means nobody is waiting, which is fine", 410, false, 1},
		{"a rejected result is not retried", 400, true, 1},
		{"an auth failure is not retried", 401, true, 1},
		{"a persistent outage gives up after the budget", 503, true, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()
			err := newPoller(srv.URL, &fakeClock{}).deliver(types.ToolResult{CallID: "c"})
			if (err != nil) != tt.wantErr || calls.Load() != tt.wantCalls {
				t.Fatalf("err=%v calls=%d, want err=%v calls=%d", err, calls.Load(), tt.wantErr, tt.wantCalls)
			}
		})
	}
}

// The delivery that matters most: the result reached dispatch, the response was
// lost, so we send it again. Dispatch answers 410 the second time (the waiter is
// gone); that must count as done, not as a failure to report.
func TestRepeatedDeliveryAfterALostResponseCountsAsDelivered(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		w.WriteHeader(410)
	}))
	defer srv.Close()
	if err := newPoller(srv.URL, &fakeClock{}).deliver(types.ToolResult{CallID: "c"}); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

// fakeDispatch serves just enough of the dispatch API for Run.
type fakeDispatch struct {
	t         *testing.T
	pollFails atomic.Int32 // polls to fail before serving the call
	call      types.ToolCall
	served    atomic.Bool
	registers atomic.Int32
	results   chan types.ToolResult
}

func newFakeDispatch(t *testing.T, call types.ToolCall, pollFails int32) (*fakeDispatch, *httptest.Server) {
	f := &fakeDispatch{t: t, call: call, results: make(chan types.ToolResult, 4)}
	f.pollFails.Store(pollFails)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/workers/register", func(w http.ResponseWriter, r *http.Request) {
		f.registers.Add(1)
		w.WriteHeader(200)
	})
	mux.HandleFunc("POST /internal/workers/{id}/heartbeat", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("GET /internal/workers/{id}/poll", func(w http.ResponseWriter, r *http.Request) {
		if f.pollFails.Add(-1) >= 0 {
			w.WriteHeader(500)
			return
		}
		if f.served.CompareAndSwap(false, true) {
			_ = json.NewEncoder(w).Encode(map[string]any{"call": f.call})
			return
		}
		<-r.Context().Done() // behave like a long-poll with nothing to do
	})
	mux.HandleFunc("POST /internal/workers/{id}/results", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Result types.ToolResult }
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.results <- body.Result
		w.WriteHeader(200)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, srv
}

func TestPollBacksOffExponentiallyThenRecovers(t *testing.T) {
	ws := t.TempDir()
	call := types.ToolCall{ID: "c1", Name: types.ToolShell, Arguments: map[string]string{"command": "echo recovered"}}
	f, srv := newFakeDispatch(t, call, 3)
	clock := &fakeClock{}
	p := newPoller(srv.URL, clock)
	p.Workspace = ws

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()

	select {
	case res := <-f.results:
		if !strings.Contains(res.Output, "recovered") {
			t.Fatalf("result = %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the worker never recovered from the failed polls")
	}
	cancel()
	<-done

	// Three failures: delays double from the base and stop at the cap.
	delays := clock.got()
	want := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond}
	if len(delays) < 3 {
		t.Fatalf("delays = %v", delays)
	}
	for i, w := range want {
		if delays[i] != w {
			t.Fatalf("delay %d = %s, want %s (all: %v)", i, delays[i], w, delays)
		}
	}
}

func TestPollRegistersAgainWhenDispatchForgotUs(t *testing.T) {
	var polls, registers atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/workers/register", func(w http.ResponseWriter, r *http.Request) {
		registers.Add(1)
		w.WriteHeader(200)
	})
	mux.HandleFunc("POST /internal/workers/{id}/heartbeat", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("GET /internal/workers/{id}/poll", func(w http.ResponseWriter, r *http.Request) {
		if polls.Add(1) == 1 {
			w.WriteHeader(404) // as if dispatch restarted and lost its registry
			return
		}
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := newPoller(srv.URL, &fakeClock{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	deadline := time.After(10 * time.Second)
	for registers.Load() < 2 {
		select {
		case <-deadline:
			t.Fatalf("registers = %d, want a second registration after the 404", registers.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	<-done
}

func TestShutdownWaitsForARunningToolAndReportsItsResult(t *testing.T) {
	ws := t.TempDir()
	call := types.ToolCall{ID: "slow", Name: types.ToolShell, Arguments: map[string]string{"command": "sleep 1; echo finished"}}
	f, srv := newFakeDispatch(t, call, 0)
	p := newPoller(srv.URL, &fakeClock{})
	p.Workspace = ws
	p.DrainTimeout = 10 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()

	// Wait until the tool is running, then ask the worker to stop.
	for !f.served.Load() {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case <-done:
		t.Fatal("Run returned while the tool was still running; its result would be lost")
	case <-time.After(300 * time.Millisecond):
	}
	select {
	case res := <-f.results:
		if !strings.Contains(res.Output, "finished") {
			t.Fatalf("result = %+v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the drained tool's result was never delivered")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the tool finished")
	}
}

func TestShutdownGivesUpOnAToolThatNeverFinishes(t *testing.T) {
	call := types.ToolCall{ID: "stuck", Name: types.ToolShell, Arguments: map[string]string{"command": "sleep 20", "timeout_seconds": "30"}}
	f, srv := newFakeDispatch(t, call, 0)
	p := newPoller(srv.URL, &fakeClock{})
	p.Workspace = t.TempDir()
	p.DrainTimeout = 300 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	for !f.served.Load() {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown hung on a stuck tool")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("shutdown took %s, longer than the drain timeout", time.Since(start))
	}
}

func TestCapabilitiesComeFromTheRealRegistry(t *testing.T) {
	caps := Capabilities()
	have := map[types.ToolName]bool{}
	for _, c := range caps {
		have[c] = true
	}
	for _, want := range []types.ToolName{types.ToolRead, types.ToolWrite, types.ToolEdit, types.ToolListDir, types.ToolGrep, types.ToolShell} {
		if !have[want] {
			t.Errorf("worker does not advertise %s", want)
		}
	}
	if have[types.ToolWebSearch] || have[types.ToolQueryDocs] {
		t.Error("a worker must not advertise gateway tools")
	}
}
