package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/Moksh-10/agent-sandbox/platform"
	"github.com/Moksh-10/agent-sandbox/types"
)

type API struct {
	Registry   *Registry
	Dispatcher *Dispatcher
	Hands      *Hands
	Picker     SandboxPicker
	Log        *slog.Logger
}

func (a *API) Mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteJSON(w, 200, map[string]string{"role": "dispatch", "status": "ok"})
	})
	mux.HandleFunc("POST /v1/hands/execute", a.execute)
	mux.HandleFunc("POST /internal/sandboxes/allocate", a.allocate)
	mux.HandleFunc("POST /internal/sandboxes/release", a.release)
	mux.HandleFunc("POST /internal/workers/register", a.registerWorker)
	mux.HandleFunc("POST /internal/workers/{id}/heartbeat", a.heartbeat)
	mux.HandleFunc("GET /internal/workers/{id}/poll", a.pollWorker)
	mux.HandleFunc("POST /internal/workers/{id}/results", a.postResult)
}

func (a *API) execute(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WorkerID string         `json:"worker_id"`
		Call     types.ToolCall `json:"call"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.WorkerID == "" {
		platform.Error(w, r, 400, "worker_id and call required")
		return
	}
	if req.Call.ID == "" || req.Call.Name == "" {
		platform.Error(w, r, 400, "call.ID and call.Name are required")
		return
	}
	// Refuse now rather than queue work nobody will pick up: the caller would
	// otherwise wait out the whole timeout before learning the worker is gone.
	if !a.Registry.Healthy(req.WorkerID) {
		platform.Error(w, r, 404, "worker "+req.WorkerID+" is not registered or has stopped sending heartbeats")
		return
	}
	res, err := a.Hands.Execute(r.Context(), req.WorkerID, req.Call)
	if err != nil {
		if errors.Is(err, ErrDuplicateCall) {
			platform.Error(w, r, http.StatusConflict, err.Error())
			return
		}
		platform.DefaultMetrics.Inc("tool_dispatch_failed_total")
		platform.Error(w, r, 502, err.Error())
		return
	}
	platform.DefaultMetrics.Inc("tool_dispatched_total", "tool", string(req.Call.Name))
	platform.DefaultMetrics.Observe("tool_execution_seconds", res.EndedAt.Sub(res.StartedAt).Seconds(), "tool", string(req.Call.Name))
	platform.WriteJSON(w, 200, map[string]any{"result": res})
}

func (a *API) allocate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SessionID == "" {
		platform.Error(w, r, 400, "session_id required")
		return
	}
	slot, err := a.Picker.Allocate(r.Context(), req.SessionID)
	if err != nil {
		platform.Error(w, r, 503, err.Error())
		return
	}
	platform.WriteJSON(w, 200, slot)
}

func (a *API) release(w http.ResponseWriter, r *http.Request) {
	var req types.SandboxSlot
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		platform.Error(w, r, 400, err.Error())
		return
	}
	_ = a.Picker.Release(context.Background(), req)
	w.WriteHeader(204)
}

func (a *API) registerWorker(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID           string            `json:"id"`
		BaseURL      string            `json:"base_url"`
		Capabilities []types.ToolName  `json:"capabilities"`
		Labels       map[string]string `json:"labels"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		platform.Error(w, r, 400, "id required")
		return
	}
	worker := types.SandboxWorker{ID: req.ID, BaseURL: req.BaseURL, Capabilities: req.Capabilities, Labels: req.Labels}
	if err := a.Registry.Register(r.Context(), worker); err != nil {
		platform.Error(w, r, 500, err.Error())
		return
	}
	a.Log.Info("sandbox worker registered", "id", worker.ID, "url", worker.BaseURL)
	platform.WriteJSON(w, 200, map[string]string{"status": "registered"})
}

func (a *API) heartbeat(w http.ResponseWriter, r *http.Request) {
	if err := a.Registry.Heartbeat(r.Context(), r.PathValue("id")); err != nil {
		platform.Error(w, r, 404, err.Error())
		return
	}
	platform.WriteJSON(w, 200, map[string]string{"status": "ok"})
}

func (a *API) pollWorker(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := a.Registry.Heartbeat(r.Context(), id); err != nil {
		platform.Error(w, r, 404, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	call, ok := a.Dispatcher.Next(ctx, id)
	if !ok {
		w.WriteHeader(204)
		return
	}
	platform.WriteJSON(w, 200, map[string]any{"call": call})
}

func (a *API) postResult(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Result types.ToolResult `json:"result"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		platform.Error(w, r, 400, err.Error())
		return
	}
	if !a.Dispatcher.Complete(body.Result) {
		platform.Error(w, r, 410, "no caller waiting for this call")
		return
	}
	platform.WriteJSON(w, 200, map[string]string{"status": "ok"})
}
