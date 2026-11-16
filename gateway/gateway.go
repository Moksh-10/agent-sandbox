// Package gateway runs the tools that need third-party API credentials.
//
// It lives on the harness side on purpose: the sandbox is where model-written
// code runs, so keys must never be reachable from it. The model sees tool names
// and arguments only; credentials stay in this package.
package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/Moksh-10/agent-sandbox/retry"
	"github.com/Moksh-10/agent-sandbox/tools"
	"github.com/Moksh-10/agent-sandbox/types"
)

type handler func(ctx context.Context, args map[string]string) (string, error)

type Gateway struct {
	handlers map[types.ToolName]handler
	maxBytes int
	log      *slog.Logger
}

// New enables exactly the tools whose credentials are configured.
func New(cfg Config, log *slog.Logger) *Gateway {
	g := &Gateway{handlers: map[types.ToolName]handler{}, maxBytes: cfg.MaxBytes, log: log}
	client := cfg.HTTP
	if client == nil {
		client = &http.Client{
			// Never follow redirects: credentials must not travel to a host
			// we did not choose.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	newUpstream := func(name, base string, auth func(*http.Request)) *upstream {
		return &upstream{
			name: name, base: base, auth: auth, client: client,
			policy:  cfg.Policy,
			breaker: retry.NewBreaker(5, 30*time.Second),
			sem:     make(chan struct{}, max(1, cfg.MaxConcurrent)),
			timeout: cfg.Timeout, maxBody: cfg.MaxBody, log: log,
		}
	}

	if cfg.ExaKey != "" {
		e := &exa{up: newUpstream("exa", cfg.ExaBase, func(r *http.Request) { r.Header.Set("x-api-key", cfg.ExaKey) })}
		g.handlers[types.ToolWebSearch] = e.search
	}
	if cfg.Context7Key != "" {
		up := newUpstream("context7", cfg.Context7Base, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+cfg.Context7Key) })
		// 202 means the library is still being indexed; worth a short wait.
		up.retryStatus = map[int]bool{http.StatusAccepted: true}
		c := &context7{up: up}
		g.handlers[types.ToolResolveLibrary] = c.resolve
		g.handlers[types.ToolQueryDocs] = c.docs
	}
	return g
}

// Has reports whether a tool is enabled.
func (g *Gateway) Has(name types.ToolName) bool {
	_, ok := g.handlers[name]
	return ok
}

// Enabled lists the enabled tools in a stable order.
func (g *Gateway) Enabled() []types.ToolName {
	var out []types.ToolName
	for _, s := range tools.Agent() {
		if g.Has(s.Name) {
			out = append(out, s.Name)
		}
	}
	return out
}

// Execute runs one call. It never returns a Go error: failures are results the
// model can read, with the same shape as sandbox tool results.
func (g *Gateway) Execute(ctx context.Context, call types.ToolCall) types.ToolResult {
	start := time.Now()
	res := types.ToolResult{CallID: call.ID, Name: call.Name, StartedAt: start, SandboxID: "gateway"}
	finish := func() types.ToolResult { res.EndedAt = time.Now(); return res }

	h, ok := g.handlers[call.Name]
	if !ok {
		res.Error = "tool " + string(call.Name) + " is not configured on this server"
		return finish()
	}
	if err := tools.Validate(call); err != nil {
		res.Error = err.Error()
		return finish()
	}

	out, err := h(ctx, call.Arguments)
	res.Output = tools.Truncate(out, g.maxBytes)
	if err != nil {
		var ge *Error
		if errors.As(err, &ge) {
			res.Error = ge.Error()
		} else {
			res.Error = string(CodeUpstream) + ": " + err.Error()
		}
	}
	// Arguments are not logged: queries can contain private text.
	g.log.Info("gateway tool", "tool", call.Name, "ms", time.Since(start).Milliseconds(), "ok", res.Error == "", "bytes", len(res.Output))
	return finish()
}
