package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/Moksh-10/agent-sandbox/platform"
	"github.com/Moksh-10/agent-sandbox/retry"
	"github.com/Moksh-10/agent-sandbox/sandbox"
	"github.com/Moksh-10/agent-sandbox/types"
)

// Poller is the worker's only connection to the rest of the system. It is
// outbound-only: it asks dispatch for work, runs it, and posts the result.
type Poller struct {
	ControlURL  string
	Token       string
	Meta        types.SandboxWorker
	Workspace   string
	Concurrency int
	Log         *slog.Logger
	HTTP        *http.Client

	// DummyEnv holds placeholder secrets (sbds_…) injected into shell env so
	// the machine never holds the real key; egress substitutes on the way out.
	DummyEnv map[string]string
	// Identity is set after a fork repair; nil for the original worker.
	Identity *sandbox.Identity
	forks    forkState

	// Zero values pick sensible defaults.
	Backoff      retry.Policy  // pacing of reconnects after failures (Delay only; retries never stop)
	Delivery     retry.Policy  // bounds retries when posting a result
	DrainTimeout time.Duration // how long shutdown waits for running tools
}

func (p *Poller) defaults() {
	if p.HTTP == nil {
		p.HTTP = &http.Client{Timeout: 40 * time.Second}
	}
	if p.Concurrency <= 0 {
		p.Concurrency = 4
	}
	if p.Backoff.Base == 0 {
		p.Backoff = retry.Policy{Base: 500 * time.Millisecond, Max: 30 * time.Second, Jitter: 0.5}
	}
	if p.Delivery.MaxAttempts == 0 {
		p.Delivery = retry.Policy{MaxAttempts: 6, Base: 500 * time.Millisecond, Max: 10 * time.Second, Jitter: 0.5}
	}
	if p.DrainTimeout == 0 {
		p.DrainTimeout = 30 * time.Second
	}
}

func (p *Poller) Run(ctx context.Context) {
	p.defaults()
	p.register(ctx)
	go p.heartbeatLoop(ctx)

	var inflight sync.WaitGroup
	sem := make(chan struct{}, p.Concurrency)
	failures := 0
	for ctx.Err() == nil {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			continue
		}
		call, status, err := p.poll(ctx)
		switch {
		case err != nil:
			<-sem
			if ctx.Err() != nil {
				continue
			}
			// Back off exponentially (with jitter, so a fleet of workers does not
			// reconnect in lockstep) and keep trying: a worker should outlive a
			// dispatch restart.
			failures++
			delay := p.Backoff.Delay(failures, 0)
			p.Log.Warn("poll failed", "error", err, "consecutive_failures", failures, "retry_in", delay.Round(time.Millisecond))
			_ = p.Backoff.Wait(ctx, delay)
		case status == http.StatusNotFound:
			<-sem // dispatch does not know us (it restarted): register again
			failures = 0
			p.register(ctx)
		case call == nil:
			<-sem
			failures = 0
		default:
			failures = 0
			inflight.Add(1)
			go func() {
				defer inflight.Done()
				defer func() { <-sem }()
				p.execute(*call)
			}()
		}
	}

	// Shutting down: stop taking work, but let running tools finish and report,
	// otherwise the harness would wait out a timeout for results we computed.
	p.Log.Info("draining running tools", "timeout", p.DrainTimeout)
	done := make(chan struct{})
	go func() { inflight.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(p.DrainTimeout):
		p.Log.Warn("tools still running after the drain timeout; abandoning them")
	}
}

func (p *Poller) register(ctx context.Context) {
	for attempt := 1; ctx.Err() == nil; attempt++ {
		err := RegisterWithControl(ctx, p.ControlURL, p.Token, p.Meta)
		if err == nil {
			p.Log.Info("registered with dispatch", "url", p.ControlURL, "worker_id", p.Meta.ID)
			return
		}
		delay := p.Backoff.Delay(attempt, 0)
		p.Log.Error("register failed", "error", err, "attempt", attempt, "retry_in", delay.Round(time.Millisecond))
		_ = p.Backoff.Wait(ctx, delay)
	}
}

func (p *Poller) heartbeatLoop(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := Heartbeat(ctx, p.ControlURL, p.Token, p.Meta.ID); err != nil {
				failures++
				// One missed beat is noise; several in a row mean dispatch will soon
				// consider this worker gone.
				level := slog.LevelDebug
				if failures >= 3 {
					level = slog.LevelWarn
				}
				p.Log.Log(ctx, level, "heartbeat failed", "error", err, "consecutive_failures", failures)
				continue
			}
			failures = 0
		}
	}
}

func (p *Poller) poll(ctx context.Context) (*types.ToolCall, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.ControlURL+"/internal/workers/"+p.Meta.ID+"/poll", nil)
	if err != nil {
		return nil, 0, err
	}
	p.auth(req)
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var out struct {
			Call types.ToolCall `json:"call"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return nil, 0, err
		}
		return &out.Call, resp.StatusCode, nil
	case http.StatusNoContent, http.StatusNotFound:
		return nil, resp.StatusCode, nil
	default:
		return nil, resp.StatusCode, platform.ResponseError(resp, "poll")
	}
}

func (p *Poller) execute(call types.ToolCall) {
	p.Log.Info("execute tool", "tool", call.Name, "call_id", call.ID)
	start := time.Now()
	var out, errMsg string
	switch call.Name {
	case types.ToolForkSandbox:
		out, errMsg = p.forkSandbox(call)
	default:
		out, errMsg = RunTool(p.Workspace, call)
	}
	res := types.ToolResult{
		CallID: call.ID, Name: call.Name, Output: out, Error: errMsg,
		StartedAt: start, EndedAt: time.Now(), SandboxID: p.Meta.ID,
	}
	if err := p.deliver(res); err != nil {
		p.Log.Error("could not deliver result", "call_id", call.ID, "error", err)
	}
	// Host-side listen discovery after mutating / shell work (kernel snitch).
	if call.Name == types.ToolShell || call.Name == types.ToolForkSandbox {
		p.reportListens()
	}
}

// deliver posts a result, retrying transient failures with backoff. It is safe
// to repeat: if the first attempt reached dispatch but the response was lost,
// the repeat gets 410 (nobody is waiting any more), which counts as delivered.
func (p *Poller) deliver(res types.ToolResult) error {
	body, err := json.Marshal(map[string]any{"result": res})
	if err != nil {
		return err
	}
	url := p.ControlURL + "/internal/workers/" + p.Meta.ID + "/results"
	return retry.Do(context.Background(), p.Delivery, func(int) error {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return retry.Permanent(err)
		}
		req.Header.Set("Content-Type", "application/json")
		p.auth(req)
		resp, err := p.HTTP.Do(req)
		if err != nil {
			return retry.Retryable(err, 0)
		}
		defer resp.Body.Close()
		switch {
		case resp.StatusCode < 300 || resp.StatusCode == http.StatusGone:
			return nil
		case platform.Transient(resp.StatusCode):
			return retry.Retryable(platform.ResponseError(resp, "deliver result"), platform.RetryAfter(resp))
		default:
			return retry.Permanent(fmt.Errorf("deliver result: HTTP %d", resp.StatusCode))
		}
	})
}

func (p *Poller) auth(req *http.Request) {
	if p.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.Token)
	}
}
