package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Moksh-10/agent-sandbox/langfuse"
	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/platform"
	"github.com/Moksh-10/agent-sandbox/tools"
	"github.com/Moksh-10/agent-sandbox/types"
)

const (
	// A third identical call in a row is almost always a stuck model.
	repeatLimit = 3
	// Consecutive empty model replies tolerated before giving up.
	emptyLimit = 2
)

// runAgent is the real loop: ask the model, run the tools it requests in the
// sandbox, feed the results back, repeat until it answers without tools.
func (r *Runner) runAgent(ctx context.Context, sess types.Session, events []types.SessionEvent) error {
	if r.Provider == nil {
		return r.fail(sess.ID, fmt.Errorf("ollama mode needs an llm provider"))
	}
	rep, err := replay(events, r.Config.MaxResultBytes)
	if err != nil {
		return r.fail(sess.ID, fmt.Errorf("rebuilding history: %w", err))
	}

	meta := sess
	meta.Status = types.SessionRunning
	meta.ErrorMessage = ""
	meta.FinalMessage = ""
	meta.TotalTools = 0
	meta.Completed = rep.Resolved
	_ = r.Sessions.PutMeta(ctx, sess.ID, meta)

	offered := r.offeredTools()
	allowed := make(map[types.ToolName]bool, len(offered))
	for _, s := range offered {
		allowed[s.Name] = true
	}
	r.Log.InfoContext(ctx, "agent tools", "tools", toolNames(offered))

	a := &agent{
		r:       r,
		id:      sess.ID,
		meta:    &meta,
		history: append([]llm.Message{{Role: llm.RoleSystem, Content: buildSystemPrompt(offered)}}, rep.Messages...),
		calls:   rep.Calls,
		iter:    rep.Iterations,
		pending: rep.Pending,
		defs:    toolDefs(offered),
		allowed: allowed,
		jobs:    newAsyncJobs(),
	}
	a.tasks = newTaskManager(a)
	a.lease = &lease{hands: r.Hands, sessions: r.Sessions, log: r.Log, sessionID: sess.ID, meta: &meta}
	defer a.lease.release()

	if !rep.HasUser {
		if err := a.userMessage(ctx, sess.UserMessage, false); err != nil {
			return err
		}
	}
	if err := a.run(ctx); err != nil {
		return r.fail(sess.ID, err)
	}
	return nil
}

type agent struct {
	r     *Runner
	id    string
	meta  *types.Session
	lease *lease

	history []llm.Message
	pending []types.ToolCall
	defs    []llm.ToolDef
	allowed map[types.ToolName]bool // tools offered to the model in this session

	jobs  *asyncJobs
	tasks *taskManager

	// ephemeral subagents keep a private history and must not complete the session.
	ephemeral bool

	pendingFinal string // set when the model answers without tools; finish() after async drain

	iter       int // model replies so far (persisted across resumes)
	calls      int // tool calls issued so far
	emptyCount int
	guard      repeatGuard
}

func (a *agent) run(ctx context.Context) error {
	cfg := a.r.Config

	// A previous harness may have died after the model asked for tools but
	// before they all ran. Finish those first so context stays coherent.
	if len(a.pending) > 0 {
		a.r.Log.InfoContext(ctx, "resuming unanswered tool calls", "count", len(a.pending))
		results := a.execute(ctx, a.pending, false)
		if err := a.record(ctx, a.pending, results); err != nil {
			return err
		}
		a.pending = nil
	}

	for a.iter < cfg.MaxIterations {
		if err := a.deliverAsync(ctx); err != nil {
			return err
		}
		done, err := a.step(ctx)
		if err != nil {
			return err
		}
		if done {
			if err := a.finishPending(ctx); err != nil {
				return err
			}
			return a.finish(ctx, a.pendingFinal, false)
		}
	}
	if err := a.finishPending(ctx); err != nil {
		return err
	}
	return a.wrapUp(ctx)
}

// finishPending waits for outstanding async tool jobs before the session ends.
func (a *agent) finishPending(ctx context.Context) error {
	if a.jobs == nil || a.jobs.runningCount() == 0 {
		return a.deliverAsync(ctx)
	}
	a.r.Log.InfoContext(ctx, "waiting for async tools before finish", "running", a.jobs.runningCount())
	results, err := a.jobs.await(ctx, nil, 120*time.Second)
	if err != nil {
		a.r.Log.WarnContext(ctx, "async wait before finish", "error", err)
	}
	return a.injectAsyncResults(ctx, results)
}

// step performs one model call and, if it asked for tools, runs them.
func (a *agent) step(ctx context.Context) (done bool, err error) {
	resp, err := a.chat(ctx, a.defs)
	if err != nil {
		return false, err
	}
	msg := resp.Message
	text := strings.TrimSpace(msg.Content)

	if text == "" && len(msg.ToolCalls) == 0 {
		a.emptyCount++
		if a.emptyCount >= emptyLimit {
			return false, llm.ErrEmptyResponse
		}
		a.iter++
		return false, a.userMessage(ctx, "Your last reply was empty. Continue the task with a tool call, or give your final answer.", true)
	}
	a.emptyCount = 0

	calls := a.assignIDs(msg.ToolCalls)
	if err := a.assistantMessage(ctx, msg.Content, calls); err != nil {
		return false, err
	}
	a.iter++
	if len(calls) == 0 {
		// Caller waits for async jobs, then finish() with this content.
		a.pendingFinal = msg.Content
		return true, nil
	}

	results := a.execute(ctx, calls, true)
	if err := a.record(ctx, calls, results); err != nil {
		return false, err
	}
	if !a.ephemeral {
		_ = a.r.Sessions.Emit(ctx, a.id, types.EventTurnCompleted, map[string]int{"iteration": a.iter, "tools": len(calls)})
	}
	return false, nil
}

// wrapUp spends the session's last model call, with tools disabled, on a
// summary: better a partial answer than silently stopping.
func (a *agent) wrapUp(ctx context.Context) error {
	a.r.Log.WarnContext(ctx, "iteration budget exhausted", "iterations", a.iter)
	note := fmt.Sprintf("You have used all %d steps. Do not call any more tools. Summarize what you completed, what is left, and give your best final answer now.", a.r.Config.MaxIterations)
	if err := a.userMessage(ctx, note, true); err != nil {
		return err
	}
	resp, err := a.chat(ctx, nil)
	if err != nil {
		return err
	}
	if err := a.assistantMessage(ctx, resp.Message.Content, nil); err != nil {
		return err
	}
	a.iter++
	return a.finish(ctx, resp.Message.Content, true)
}

// chat makes one bounded model call.
func (a *agent) chat(ctx context.Context, defs []llm.ToolDef) (llm.Response, error) {
	// Shrink old tool output on our side, visibly, before the model server
	// would silently drop the start of the prompt.
	if n := compact(a.history, defs, a.r.Config.ContextBudget); n > 0 {
		platform.DefaultMetrics.Add("context_compacted_results_total", float64(n))
		a.r.Log.InfoContext(ctx, "context compacted", "stubbed_results", n,
			"estimated_tokens", estimateTokens(a.history, defs), "budget", a.r.Config.ContextBudget)
	}

	toolNames := make([]string, 0, len(defs))
	for _, d := range defs {
		toolNames = append(toolNames, d.Name)
	}
	genCtx, endGen := a.r.tracer().StartGeneration(ctx, langfuse.GenerationInfo{
		Name:  fmt.Sprintf("llm-round-%d", a.iter+1),
		Model: a.r.Config.Model,
		ModelParameters: map[string]any{
			"temperature": a.r.Config.Temperature,
			"num_ctx":     a.r.Config.NumCtx,
		},
		Input: map[string]any{
			"message_count":    len(a.history),
			"tool_count":       len(defs),
			"tools":            toolNames,
			"estimated_tokens": estimateTokens(a.history, defs),
		},
		Iteration: a.iter + 1,
	})

	callCtx, cancel := context.WithTimeout(genCtx, a.r.Config.LLMTimeout)
	defer cancel()
	began := time.Now()
	resp, err := a.r.Provider.Chat(callCtx, llm.Request{Messages: a.history, Tools: defs})
	m := platform.DefaultMetrics
	m.Observe("model_call_duration_seconds", time.Since(began).Seconds(), "model", a.r.Config.Model)
	if err != nil {
		m.Inc("model_calls_total", "model", a.r.Config.Model, "status", "error")
		endGen(langfuse.GenerationResult{Err: err})
		return llm.Response{}, fmt.Errorf("model call: %w", err)
	}
	m.Inc("model_calls_total", "model", a.r.Config.Model, "status", "ok")
	m.Add("model_tokens_total", float64(resp.Usage.PromptTokens), "model", a.r.Config.Model, "type", "prompt")
	m.Add("model_tokens_total", float64(resp.Usage.CompletionTokens), "model", a.r.Config.Model, "type", "completion")
	a.r.Log.InfoContext(ctx, "model reply", "iteration", a.iter+1,
		"tool_calls", len(resp.Message.ToolCalls),
		"prompt_tokens", resp.Usage.PromptTokens, "completion_tokens", resp.Usage.CompletionTokens)

	out := map[string]any{
		"content":    truncateTrace(resp.Message.Content, 4000),
		"tool_calls": len(resp.Message.ToolCalls),
	}
	if len(resp.Message.ToolCalls) > 0 {
		names := make([]string, 0, len(resp.Message.ToolCalls))
		for _, tc := range resp.Message.ToolCalls {
			names = append(names, tc.Name)
		}
		out["tools"] = names
	}
	endGen(langfuse.GenerationResult{
		Output:           out,
		PromptTokens:     resp.Usage.PromptTokens,
		CompletionTokens: resp.Usage.CompletionTokens,
	})

	// The server's own count is the truth; warn if we are close to the window.
	if n := a.r.Config.NumCtx; n > 0 && resp.Usage.PromptTokens > n*9/10 {
		a.r.Log.WarnContext(ctx, "prompt is close to the context window",
			"prompt_tokens", resp.Usage.PromptTokens, "num_ctx", n)
	}
	return resp, nil
}

func truncateTrace(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…[truncated]"
}

// assignIDs gives each requested call a stable id; Ollama does not supply one.
func (a *agent) assignIDs(in []llm.ToolCall) []types.ToolCall {
	out := make([]types.ToolCall, 0, len(in))
	for _, c := range in {
		a.calls++
		out = append(out, types.ToolCall{
			ID:        fmt.Sprintf("%s-c%03d", a.id, a.calls),
			SessionID: a.id,
			Turn:      a.iter + 1,
			Name:      types.ToolName(c.Name),
			Arguments: llm.StringArgs(c.Arguments),
		})
	}
	return out
}

// execute runs one model turn's calls and returns one result per call, in
// order. Nothing here returns an error: problems the model can act on
// (bad arguments, a dead sandbox) become error results it will see.
//
// Tools marked Async start in the background and return a "running"
// acknowledgement; the real output arrives via deliverAsync / await_tools.
func (a *agent) execute(ctx context.Context, calls []types.ToolCall, announce bool) []types.ToolResult {
	results := make([]types.ToolResult, len(calls))
	var runnable []int

	for i, c := range calls {
		if announce && !a.ephemeral {
			_ = a.r.Sessions.Emit(ctx, a.id, types.EventToolCall, c)
		}
		switch err := a.precheck(i, c); {
		case err != nil:
			results[i] = errorResult(c, err.Error())
		case tools.KindOf(c.Name) == tools.KindControl:
			results[i] = a.runControl(ctx, c)
		default:
			runnable = append(runnable, i)
		}
	}
	if len(runnable) == 0 {
		return results
	}

	// Gateway tools run here, where the credentials are. Sandbox tools go to
	// the worker, and only they need a sandbox: a session that only searches
	// the web never provisions one.
	var sandboxIdx []int
	for _, i := range runnable {
		if tools.KindOf(calls[i].Name) == tools.KindSandbox {
			sandboxIdx = append(sandboxIdx, i)
		}
	}
	var slot types.SandboxSlot
	if len(sandboxIdx) > 0 {
		var err error
		if slot, err = a.lease.get(ctx); err != nil {
			for _, i := range sandboxIdx {
				results[i] = errorResult(calls[i], "no sandbox is available right now ("+err.Error()+"); try again or finish without it")
			}
		}
	}

	var wg sync.WaitGroup
	lost := make([]error, len(calls))
	var computerIdx []int // Anthropic/OpenAI: computer actions in one turn run in order, not in parallel
	for _, i := range runnable {
		if results[i].Error != "" {
			continue // sandbox allocation already failed
		}
		if calls[i].Name == types.ToolComputer {
			computerIdx = append(computerIdx, i)
			continue
		}
		call := calls[i]
		kind := "sandbox"
		if tools.KindOf(call.Name) == tools.KindGateway {
			kind = "gateway"
		}
		run := func(tctx context.Context) types.ToolResult {
			if kind == "gateway" {
				return a.r.gateway().Execute(tctx, call)
			}
			res, err := a.r.Hands.Execute(tctx, slot.SandboxID, call)
			if err != nil {
				lost[i] = err
				return errorResult(call, "the sandbox did not respond ("+err.Error()+"); it may have been replaced, so retry the call or take another approach")
			}
			return res
		}

		// Async is opt-in per call (argument async=true) on tools marked Spec.Async,
		// matching OpenAI's async tool calling: the definition allows it, the call chooses it.
		if isAsyncTool(call.Name) && a.jobs != nil && wantsAsync(call) {
			results[i] = a.jobs.start(call, func() types.ToolResult {
				return a.execTraced(ctx, call, kind, run)
			})
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = a.execTraced(ctx, call, kind, run)
		}()
	}
	wg.Wait()

	// Computer batch: sequential. A type depends on the preceding click having focus.
	haltComputer := false
	for _, i := range computerIdx {
		call := calls[i]
		if haltComputer {
			results[i] = errorResult(call, "Not executed: an earlier computer action in this turn failed.")
			continue
		}
		results[i] = a.execTraced(ctx, call, "sandbox", func(tctx context.Context) types.ToolResult {
			res, err := a.r.Hands.Execute(tctx, slot.SandboxID, call)
			if err != nil {
				lost[i] = err
				return errorResult(call, "the sandbox did not respond ("+err.Error()+"); it may have been replaced, so retry the call or take another approach")
			}
			return res
		})
		if results[i].Error != "" {
			haltComputer = true
		}
	}

	for _, err := range lost {
		if err != nil {
			a.lease.lost(ctx, err.Error())
			break
		}
	}
	return results
}

func (a *agent) runControl(ctx context.Context, c types.ToolCall) types.ToolResult {
	started := time.Now()
	out, errMsg := a.handleControl(ctx, c)
	return types.ToolResult{
		CallID: c.ID, Name: c.Name, Output: out, Error: errMsg,
		StartedAt: started, EndedAt: time.Now(),
	}
}

func (a *agent) handleControl(ctx context.Context, c types.ToolCall) (string, string) {
	switch c.Name {
	case types.ToolListAsyncJobs:
		if a.jobs == nil {
			return "(no async tool jobs)", ""
		}
		return a.jobs.list(), ""
	case types.ToolAwaitTools:
		if a.jobs == nil {
			return "(no async tool jobs)", ""
		}
		timeout := 120 * time.Second
		if s := strings.TrimSpace(c.Arguments["timeout_seconds"]); s != "" {
			if n, err := strconv.Atoi(s); err == nil && n > 0 {
				timeout = time.Duration(n) * time.Second
			}
		}
		results, err := a.jobs.await(ctx, parseCallIDs(c.Arguments["call_ids"]), timeout)
		// Results are returned in this tool output (already marked delivered),
		// so we do not also inject them as user messages.
		if err != nil {
			return formatAsyncResults(results), err.Error()
		}
		return formatAsyncResults(results), ""
	case types.ToolStartAsyncTask:
		if a.tasks == nil {
			return "", "background tasks are not available in this context"
		}
		readonly := strings.EqualFold(c.Arguments["readonly"], "true") || c.Arguments["readonly"] == "1"
		id, err := a.tasks.start(ctx, c.Arguments["goal"], readonly)
		if err != nil {
			return "", err.Error()
		}
		return "status: running\ntask_id: " + id + "\nUse check_async_task to read the result.", ""
	case types.ToolCheckAsyncTask:
		if a.tasks == nil {
			return "", "background tasks are not available in this context"
		}
		out, err := a.tasks.check(c.Arguments["task_id"])
		if err != nil {
			return "", err.Error()
		}
		return out, ""
	case types.ToolListAsyncTasks:
		if a.tasks == nil {
			return "(no background tasks)", ""
		}
		return a.tasks.list(), ""
	case types.ToolCancelAsyncTask:
		if a.tasks == nil {
			return "", "background tasks are not available in this context"
		}
		out, err := a.tasks.cancel(c.Arguments["task_id"])
		if err != nil {
			return "", err.Error()
		}
		return out, ""
	default:
		return "", "unknown control tool " + string(c.Name)
	}
}

func formatAsyncResults(results []types.ToolResult) string {
	if len(results) == 0 {
		return "(no results)"
	}
	var b strings.Builder
	for _, res := range results {
		fmt.Fprintf(&b, "### %s (%s)\n", res.CallID, res.Name)
		if res.Error != "" {
			fmt.Fprintf(&b, "error: %s\n", res.Error)
		}
		b.WriteString(res.Output)
		if !strings.HasSuffix(res.Output, "\n") {
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String())
}

// deliverAsync injects any finished async tool outputs into the conversation
// before the next model call (and mentions running background tasks).
func (a *agent) deliverAsync(ctx context.Context) error {
	if a.jobs != nil {
		if err := a.injectAsyncResults(ctx, a.jobs.takeReady()); err != nil {
			return err
		}
	}
	if a.tasks != nil {
		if note := a.tasks.runningSnapshot(); note != "" {
			// Soft reminder only once per step via a short log; the system prompt
			// already teaches check_async_task. Avoid spamming history.
			a.r.Log.DebugContext(ctx, "background tasks running", "detail", note)
		}
	}
	return nil
}

func (a *agent) injectAsyncResults(ctx context.Context, results []types.ToolResult) error {
	for _, res := range results {
		text := fmt.Sprintf("[async tool result]\ncall_id: %s\ntool: %s\n%s", res.CallID, res.Name, resultText(res, a.r.Config.MaxResultBytes))
		if err := a.userMessage(ctx, text, true); err != nil {
			return err
		}
		a.r.Log.InfoContext(ctx, "async tool delivered", "tool", res.Name, "call_id", res.CallID, "error", res.Error != "")
	}
	return nil
}

// execTraced runs one tool call under a Langfuse tool observation.
func (a *agent) execTraced(ctx context.Context, call types.ToolCall, kind string, fn func(context.Context) types.ToolResult) types.ToolResult {
	tctx, end := a.r.tracer().StartTool(ctx, langfuse.ToolInfo{
		Name:      string(call.Name),
		CallID:    call.ID,
		Kind:      kind,
		Arguments: call.Arguments,
	})
	res := fn(tctx)
	end(langfuse.ToolResult{Output: res.Output, Error: res.Error})
	return res
}

// precheck rejects calls that should not be executed.
func (a *agent) precheck(index int, c types.ToolCall) error {
	if index >= a.r.Config.MaxToolsPerTurn {
		return fmt.Errorf("too many tool calls in one step (limit %d); this call was skipped, issue it in a later step", a.r.Config.MaxToolsPerTurn)
	}
	if _, known := tools.Lookup(c.Name); known && !a.allowed[c.Name] {
		return fmt.Errorf("tool %q is not available in this session; available tools: %s", c.Name, strings.Join(a.allowedNames(), ", "))
	}
	if err := tools.Validate(c); err != nil {
		return err
	}
	if n := a.guard.observe(c); n >= repeatLimit {
		return fmt.Errorf("you have made this exact call %d times in a row; repeating it will not change the outcome, so try something different", n)
	}
	return nil
}

// record writes results to the session log and the in-memory context, in the
// order the calls were made.
func (a *agent) record(ctx context.Context, calls []types.ToolCall, results []types.ToolResult) error {
	for i, res := range results {
		if res.CallID == "" {
			res.CallID = calls[i].ID
		}
		res.Name = calls[i].Name
		if !a.ephemeral {
			if err := a.r.Sessions.Emit(ctx, a.id, types.EventToolResult, res); err != nil {
				return fmt.Errorf("recording tool result: %w", err)
			}
		}
		a.history = append(a.history, toolMessage(res, a.r.Config.MaxResultBytes))
		status := "ok"
		if res.Error != "" {
			status = "error"
		}
		if isAsyncPlaceholder(res) {
			status = "async"
		}
		platform.DefaultMetrics.Inc("tool_calls_total", "tool", string(res.Name), "status", status)
		if !a.ephemeral {
			a.meta.Completed++
		}
		a.r.Log.InfoContext(ctx, "tool result", "tool", res.Name, "error", res.Error != "", "async", isAsyncPlaceholder(res), "bytes", len(res.Output))
	}
	if !a.ephemeral {
		_ = a.r.Sessions.PutMeta(ctx, a.id, *a.meta)
	}
	return nil
}

func (a *agent) userMessage(ctx context.Context, text string, synthetic bool) error {
	if !a.ephemeral {
		if err := a.r.Sessions.Emit(ctx, a.id, types.EventUserMessage, map[string]any{"text": text, "synthetic": synthetic}); err != nil {
			return fmt.Errorf("recording message: %w", err)
		}
	}
	a.history = append(a.history, llm.Message{Role: llm.RoleUser, Content: text})
	return nil
}

func (a *agent) assistantMessage(ctx context.Context, content string, calls []types.ToolCall) error {
	if !a.ephemeral {
		if err := a.r.Sessions.Emit(ctx, a.id, types.EventAssistantMessage, types.AssistantMessage{Content: content, ToolCalls: calls}); err != nil {
			return fmt.Errorf("recording model reply: %w", err)
		}
	}
	msg := llm.Message{Role: llm.RoleAssistant, Content: content}
	for _, c := range calls {
		msg.ToolCalls = append(msg.ToolCalls, llm.ToolCall{Name: string(c.Name), Arguments: llm.AnyArgs(c.Arguments)})
	}
	a.history = append(a.history, msg)
	return nil
}

func (a *agent) finish(ctx context.Context, final string, budgetExhausted bool) error {
	if a.ephemeral {
		return nil // assistant message already recorded in history by step
	}
	a.meta.Status = types.SessionCompleted
	a.meta.FinalMessage = final
	if err := a.r.Sessions.PutMeta(ctx, a.id, *a.meta); err != nil {
		return fmt.Errorf("saving final state: %w", err)
	}
	_ = a.r.Sessions.Emit(ctx, a.id, types.EventSessionCompleted, map[string]any{
		"final": final, "iterations": a.iter, "tool_calls": a.calls, "budget_exhausted": budgetExhausted,
	})
	a.r.Log.InfoContext(ctx, "session completed", "iterations", a.iter, "tool_calls", a.calls)
	return nil
}

func toolDefs(specs []tools.Spec) []llm.ToolDef {
	defs := make([]llm.ToolDef, 0, len(specs))
	for _, s := range specs {
		defs = append(defs, llm.ToolDef{Name: string(s.Name), Description: s.Description, Parameters: s.Schema()})
	}
	return defs
}

func toolNames(specs []tools.Spec) []string {
	names := make([]string, 0, len(specs))
	for _, s := range specs {
		names = append(names, string(s.Name))
	}
	return names
}

func (a *agent) allowedNames() []string {
	var names []string
	for _, n := range tools.Names() {
		if a.allowed[types.ToolName(n)] {
			names = append(names, n)
		}
	}
	return names
}

func errorResult(c types.ToolCall, msg string) types.ToolResult {
	return types.ToolResult{CallID: c.ID, Name: c.Name, Error: msg}
}

// repeatGuard counts identical calls made back to back.
type repeatGuard struct {
	last string
	n    int
}

func (g *repeatGuard) observe(c types.ToolCall) int {
	key := callKey(c)
	if key == g.last {
		g.n++
	} else {
		g.last, g.n = key, 1
	}
	return g.n
}

func callKey(c types.ToolCall) string {
	keys := make([]string, 0, len(c.Arguments))
	for k := range c.Arguments {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(string(c.Name))
	for _, k := range keys {
		v, _ := json.Marshal(c.Arguments[k])
		b.WriteString("|" + k + "=" + string(v))
	}
	return b.String()
}
