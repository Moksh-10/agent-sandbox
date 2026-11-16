package harness

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Moksh-10/agent-sandbox/platform"
)

type API struct {
	Runner *Runner
	Log    *slog.Logger
	// BaseCtx is the parent of every run. Cancelling it interrupts runs that
	// outlast the shutdown grace period; they stay resumable.
	BaseCtx context.Context

	runs     sync.WaitGroup
	draining atomic.Bool
	active   atomic.Int32 // sessions running now, bounded by MaxConcurrentSessions
}

// acquireSlot reserves one of the concurrent-session slots without blocking.
func (a *API) acquireSlot() bool {
	max := int32(a.Runner.Config.MaxConcurrentSessions)
	if max < 1 {
		max = 1
	}
	for {
		n := a.active.Load()
		if n >= max {
			return false
		}
		if a.active.CompareAndSwap(n, n+1) {
			platform.DefaultMetrics.Set("sessions_active", float64(n+1))
			return true
		}
	}
}

func (a *API) releaseSlot() {
	platform.DefaultMetrics.Set("sessions_active", float64(a.active.Add(-1)))
}

func (a *API) Mount(mux *http.ServeMux) {
	// /health only says the process is up (and is open to probes). /ready says
	// whether it can actually do work.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteJSON(w, 200, map[string]string{"role": "harness", "status": "ok"})
	})
	mux.HandleFunc("GET /ready", a.ready)
	// POST /v1/sessions/{id}/wake?mode=mock|ollama
	mux.HandleFunc("POST /v1/sessions/{id}/wake", a.wake)
}

func (a *API) wake(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	mode := r.URL.Query().Get("mode")
	if mode != "" && !ValidMode(mode) {
		platform.Error(w, r, http.StatusBadRequest, "mode must be mock or ollama")
		return
	}
	if mode == "" {
		mode = a.Runner.Config.Mode
	}
	if a.draining.Load() {
		w.Header().Set("Retry-After", "5")
		platform.Error(w, r, http.StatusServiceUnavailable, "harness is shutting down; wake the session again shortly")
		return
	}

	// Waking is idempotent: if the session is already running here, the caller's
	// intent is already satisfied, so say so instead of starting a second loop.
	if a.Runner.IsRunning(id) {
		platform.WriteJSON(w, 202, map[string]any{"session_id": id, "status": "running", "mode": mode, "already_running": true})
		return
	}
	if !a.acquireSlot() {
		platform.DefaultMetrics.Inc("wakes_rejected_total", "reason", "capacity")
		w.Header().Set("Retry-After", "5")
		platform.Error(w, r, http.StatusTooManyRequests,
			fmt.Sprintf("this harness is already running %d sessions (the limit); retry shortly", a.Runner.Config.MaxConcurrentSessions))
		return
	}

	a.runs.Add(1)
	reqID := platform.RequestID(r.Context())
	go func() {
		defer a.runs.Done()
		defer a.releaseSlot()
		base := a.BaseCtx
		if base == nil {
			base = context.Background()
		}
		ctx, cancel := context.WithTimeout(platform.WithSession(platform.WithRequestID(base, reqID), id), a.Runner.Config.WakeTimeout)
		defer cancel()
		switch err := a.Runner.Wake(ctx, id, mode); {
		case errors.Is(err, ErrAlreadyRunning):
			a.Log.InfoContext(ctx, "wake ignored: already running")
		case err != nil:
			a.Log.ErrorContext(ctx, "wake failed", "error", err)
		}
	}()
	platform.WriteJSON(w, 202, map[string]any{"session_id": id, "status": "running", "mode": mode})
}

// BeginDrain stops accepting new wakes.
func (a *API) BeginDrain() { a.draining.Store(true) }

// Wait blocks until running sessions finish or the timeout passes; it reports
// whether everything finished.
func (a *API) Wait(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() { a.runs.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// ready checks the things a session needs. A broken Ollama setup is the most
// common first-run problem, so it is reported here instead of mid-session.
func (a *API) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	cfg := a.Runner.Config

	checks := map[string]string{}
	ok := true
	check := func(name string, target any, critical bool) {
		p, can := target.(Pinger)
		if !can || target == nil {
			checks[name] = "not checked"
			return
		}
		if err := p.Ping(ctx); err != nil {
			checks[name] = "error: " + err.Error()
			if critical {
				ok = false
			}
			return
		}
		checks[name] = "ok"
	}
	check("session_service", a.Runner.Sessions, true)
	check("dispatch", a.Runner.Hands, true)
	if cfg.Mode == ModeOllama {
		check("model", a.Runner.Provider, true)
	} else if p, can := a.Runner.Provider.(Pinger); can {
		// Mock mode does not need a model, but say whether one is usable.
		if err := p.Ping(ctx); err != nil {
			checks["model"] = "unavailable (not needed in mock mode): " + err.Error()
		} else {
			checks["model"] = "ok"
		}
	}

	draining := a.draining.Load()
	if draining {
		ok = false
	}
	status, code := "ready", http.StatusOK
	if !ok {
		status, code = "not_ready", http.StatusServiceUnavailable
	}
	platform.WriteJSON(w, code, map[string]any{
		"status":       status,
		"draining":     draining,
		"default_mode": cfg.Mode,
		"model":        cfg.Model,
		"tools":        toolNames(a.Runner.offeredTools()),
		"checks":       checks,
		"message":      fmt.Sprintf("%d of %d checks ok", countOK(checks), len(checks)),
	})
}

func countOK(checks map[string]string) int {
	n := 0
	for _, v := range checks {
		if v == "ok" {
			n++
		}
	}
	return n
}
