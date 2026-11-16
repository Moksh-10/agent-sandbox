package harness

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Moksh-10/agent-sandbox/langfuse"
	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/platform"
	"github.com/Moksh-10/agent-sandbox/tools"
	"github.com/Moksh-10/agent-sandbox/types"
)

// ErrAlreadyRunning is returned when a session is woken while another harness
// goroutine is already running it.
var ErrAlreadyRunning = errors.New("session is already running")

// Runner is the stateless brain. Everything it knows about a session comes from
// the session service, so any Runner can pick up any session (wake) and a
// crashed one loses nothing.
type Runner struct {
	Sessions Sessions
	Hands    Hands
	Gateway  Gateway         // credentialed tools; nil means none are configured
	Provider llm.Provider    // only used in ollama mode
	Tracer   langfuse.Tracer // optional; nil means no Langfuse export
	Config   Config
	Log      *slog.Logger

	running sync.Map // session id -> struct{}: sessions this process is running now
}

func (r *Runner) tracer() langfuse.Tracer {
	if r.Tracer == nil {
		return langfuse.Noop{}
	}
	return r.Tracer
}

// IsRunning reports whether this process is currently running the session.
func (r *Runner) IsRunning(sessionID string) bool {
	_, ok := r.running.Load(sessionID)
	return ok
}

func (r *Runner) gateway() Gateway {
	if r.Gateway == nil {
		return noGateway{}
	}
	return r.Gateway
}

// offeredTools is what the model may use in a session: every tool, narrowed by
// the allowlist, read-only mode, and which gateway tools actually have keys.
func (r *Runner) offeredTools() []tools.Spec {
	allow := make(map[types.ToolName]bool, len(r.Config.ToolAllowlist))
	for _, n := range r.Config.ToolAllowlist {
		allow[n] = true
	}
	gw := r.gateway()
	var out []tools.Spec
	for _, s := range tools.Agent() {
		switch {
		case len(allow) > 0 && !allow[s.Name]:
		case r.Config.ReadOnly && s.Mutates:
		case s.Kind == tools.KindGateway && !gw.Has(s.Name):
		default:
			// KindControl and KindSandbox tools need no extra credentials.
			out = append(out, s)
		}
	}
	return out
}

// Wake runs (or resumes) a session to completion. mode "" uses the default.
//
// A session runs at most once at a time per process: waking one that is already
// running returns ErrAlreadyRunning instead of starting a second loop that would
// interleave tool calls and events with the first.
func (r *Runner) Wake(ctx context.Context, sessionID, mode string) error {
	if mode == "" {
		mode = r.Config.Mode
	}
	if !ValidMode(mode) {
		return fmt.Errorf("unknown mode %q", mode)
	}
	if _, loaded := r.running.LoadOrStore(sessionID, struct{}{}); loaded {
		return ErrAlreadyRunning
	}
	defer r.running.Delete(sessionID)

	ctx = platform.WithSession(ctx, sessionID)
	started := time.Now()

	sess, err := r.Sessions.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	events, err := r.Sessions.GetEvents(ctx, sessionID, 0)
	if err != nil {
		return err
	}
	r.Log.InfoContext(ctx, "harness wake", "mode", mode, "events", len(events), "status", sess.Status)
	if sess.Status == types.SessionCompleted {
		return nil
	}
	_ = r.Sessions.Emit(ctx, sessionID, types.EventHarnessWake, map[string]any{
		"prior_events": len(events), "mode": mode,
	})

	ctx, endTrace := r.tracer().StartRun(ctx, langfuse.RunInfo{
		Name:      "agent-wake",
		SessionID: sessionID,
		Mode:      mode,
		RequestID: platform.RequestID(ctx),
		Input: map[string]any{
			"user_message": sess.UserMessage,
			"prior_events": len(events),
			"status":       sess.Status,
		},
		Metadata: map[string]string{"model": r.Config.Model},
	})
	defer func() {
		out := map[string]any{"status": "completed"}
		if err != nil {
			out["status"] = "failed"
		}
		endTrace(out, err)
	}()

	switch mode {
	case ModeOllama:
		err = r.runAgent(ctx, sess, events)
	default:
		err = r.runMock(ctx, sess)
	}

	status := "completed"
	if err != nil {
		status = "failed"
	}
	platform.DefaultMetrics.Inc("sessions_finished_total", "mode", mode, "status", status)
	platform.DefaultMetrics.Observe("session_duration_seconds", time.Since(started).Seconds(), "mode", mode)
	return err
}

// fail records the failure durably. It uses its own context: the run's context
// may be the very thing that expired.
func (r *Runner) fail(sessionID string, cause error) error {
	ctx, cancel := context.WithTimeout(platform.WithSession(context.Background(), sessionID), 5*time.Second)
	defer cancel()
	sess, err := r.Sessions.Get(ctx, sessionID)
	if err == nil {
		sess.Status = types.SessionFailed
		sess.ErrorMessage = cause.Error()
		_ = r.Sessions.PutMeta(ctx, sessionID, sess)
	}
	_ = r.Sessions.Emit(ctx, sessionID, types.EventSessionFailed, map[string]string{"error": cause.Error()})
	r.Log.ErrorContext(ctx, "session failed", "error", cause)
	return cause
}
