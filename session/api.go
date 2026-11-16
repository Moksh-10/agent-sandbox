package session

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"

	"github.com/Moksh-10/agent-sandbox/platform"
	"github.com/Moksh-10/agent-sandbox/types"
)

type API struct {
	Store *Store
	Log   *slog.Logger
}

func (a *API) Mount(mux *http.ServeMux) {
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		platform.WriteJSON(w, 200, map[string]string{"role": "session", "status": "ok"})
	})
	mux.HandleFunc("POST /v1/sessions", a.createSession)
	mux.HandleFunc("GET /v1/sessions/{id}", a.getSession)
	mux.HandleFunc("GET /v1/sessions/{id}/events", a.getEvents)
	mux.HandleFunc("POST /v1/sessions/{id}/events", a.emitEvent)
	mux.HandleFunc("PUT /v1/sessions/{id}/meta", a.putMeta)
}

// keyPattern bounds idempotency keys: short, printable, safe to log.
var keyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// storeError maps a store failure to a response: a missing session is the
// caller's problem (404); anything else, such as a full disk, is ours (500).
func storeError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrNotFound) {
		platform.Error(w, r, http.StatusNotFound, err.Error())
		return
	}
	platform.Error(w, r, http.StatusInternalServerError, err.Error())
}

// createSession honors an Idempotency-Key header: repeating a create with the
// same key returns the original session (200) instead of making another (201).
func (a *API) createSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Message == "" {
		platform.Error(w, r, http.StatusBadRequest, "message required")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key != "" && !keyPattern.MatchString(key) {
		platform.Error(w, r, http.StatusBadRequest, "Idempotency-Key must be 1-128 characters of letters, digits and . _ : -")
		return
	}
	sess, created, err := a.Store.CreateWithKey(r.Context(), req.Message, key)
	if err != nil {
		storeError(w, r, err)
		return
	}
	if !created {
		a.Log.InfoContext(r.Context(), "session create replayed", "id", sess.ID)
		w.Header().Set("Idempotent-Replayed", "true")
		platform.WriteJSON(w, http.StatusOK, sess)
		return
	}
	platform.DefaultMetrics.Inc("sessions_created_total")
	platform.DefaultMetrics.Set("sessions_stored", float64(a.Store.Count()))
	a.Log.InfoContext(r.Context(), "session created", "id", sess.ID)
	platform.WriteJSON(w, http.StatusCreated, sess)
}

func (a *API) getSession(w http.ResponseWriter, r *http.Request) {
	sess, err := a.Store.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		storeError(w, r, err)
		return
	}
	platform.WriteJSON(w, 200, sess)
}

func (a *API) getEvents(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.Atoi(r.URL.Query().Get("after"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	events, err := a.Store.GetEvents(r.Context(), r.PathValue("id"), after, limit)
	if err != nil {
		storeError(w, r, err)
		return
	}
	platform.WriteJSON(w, 200, map[string]any{"events": events})
}

// emitEvent appends one event. A client that supplies "key" can resend after a
// timeout without risk: the same key returns the original event (200) and
// appends nothing.
func (a *API) emitEvent(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
		Key     string          `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Type == "" {
		platform.Error(w, r, http.StatusBadRequest, "type required")
		return
	}
	if req.Key != "" && !keyPattern.MatchString(req.Key) {
		platform.Error(w, r, http.StatusBadRequest, "key must be 1-128 characters of letters, digits and . _ : -")
		return
	}
	ev, dup, err := a.Store.EmitWithKey(r.Context(), r.PathValue("id"), req.Type, req.Payload, req.Key)
	if err != nil {
		storeError(w, r, err)
		return
	}
	if dup {
		platform.DefaultMetrics.Inc("events_deduplicated_total")
		w.Header().Set("Idempotent-Replayed", "true")
		platform.WriteJSON(w, http.StatusOK, ev)
		return
	}
	platform.DefaultMetrics.Inc("events_appended_total", "type", req.Type)
	platform.WriteJSON(w, http.StatusCreated, ev)
}

func (a *API) putMeta(w http.ResponseWriter, r *http.Request) {
	var req types.Session
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		platform.Error(w, r, http.StatusBadRequest, err.Error())
		return
	}
	id := r.PathValue("id")
	if err := a.Store.Patch(r.Context(), id, func(s *types.Session) {
		if req.Status != "" {
			s.Status = req.Status
		}
		// Full replace of the mutable fields: the harness always sends the
		// complete meta it holds, so clearing (e.g. a stale error) works. This
		// makes the call idempotent: repeating it changes nothing further.
		s.SandboxID = req.SandboxID
		s.SandboxURL = req.SandboxURL
		s.TotalTools = req.TotalTools
		s.Completed = req.Completed
		s.ErrorMessage = req.ErrorMessage
		s.FinalMessage = req.FinalMessage
	}); err != nil {
		storeError(w, r, err)
		return
	}
	sess, _ := a.Store.Get(r.Context(), id)
	platform.WriteJSON(w, 200, sess)
}
