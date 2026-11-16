package harness

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Moksh-10/agent-sandbox/langfuse"
	"github.com/Moksh-10/agent-sandbox/llm"
	"github.com/Moksh-10/agent-sandbox/tools"
	"github.com/Moksh-10/agent-sandbox/types"
)

// Background subagent tasks (LangChain-style async agents): the orchestrator
// stays free while a nested loop works on a goal and reports back.

type asyncTask struct {
	ID        string
	Goal      string
	Status    string // running | completed | failed | cancelled
	Result    string
	Error     string
	StartedAt time.Time
	EndedAt   time.Time
	cancel    context.CancelFunc
}

type taskManager struct {
	mu     sync.Mutex
	byID   map[string]*asyncTask
	order  []string
	seq    atomic.Uint64
	parent *agent
}

func newTaskManager(parent *agent) *taskManager {
	return &taskManager{byID: map[string]*asyncTask{}, parent: parent}
}

func (m *taskManager) start(ctx context.Context, goal string, readonly bool) (string, error) {
	goal = strings.TrimSpace(goal)
	if goal == "" {
		return "", fmt.Errorf("goal is required")
	}
	id := fmt.Sprintf("%s-task%02d", m.parent.id, m.seq.Add(1))
	taskCtx, cancel := context.WithCancel(ctx)
	t := &asyncTask{
		ID: id, Goal: goal, Status: "running",
		StartedAt: time.Now(), cancel: cancel,
	}
	m.mu.Lock()
	m.byID[id] = t
	m.order = append(m.order, id)
	m.mu.Unlock()

	_ = m.parent.r.Sessions.Emit(ctx, m.parent.id, types.EventTaskStarted, map[string]any{
		"task_id": id, "goal": goal, "readonly": readonly,
	})

	go m.run(taskCtx, t, readonly)
	return id, nil
}

func (m *taskManager) run(ctx context.Context, t *asyncTask, readonly bool) {
	defer t.cancel()
	result, err := m.parent.runSubagent(ctx, t.ID, t.Goal, readonly)

	m.mu.Lock()
	if t.Status == "cancelled" {
		m.mu.Unlock()
		return
	}
	t.EndedAt = time.Now()
	if err != nil {
		t.Status = "failed"
		t.Error = err.Error()
		t.Result = result
	} else {
		t.Status = "completed"
		t.Result = result
	}
	status, res, errMsg := t.Status, t.Result, t.Error
	m.mu.Unlock()

	emitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = m.parent.r.Sessions.Emit(emitCtx, m.parent.id, types.EventTaskCompleted, map[string]any{
		"task_id": t.ID, "status": status, "result": res, "error": errMsg,
	})
}

func (m *taskManager) check(id string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.byID[id]
	if !ok {
		return "", fmt.Errorf("unknown task_id %q", id)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "task_id: %s\nstatus: %s\ngoal: %s\nstarted: %s\n", t.ID, t.Status, t.Goal, t.StartedAt.Format(time.RFC3339))
	if !t.EndedAt.IsZero() {
		fmt.Fprintf(&b, "ended: %s\n", t.EndedAt.Format(time.RFC3339))
	}
	if t.Error != "" {
		fmt.Fprintf(&b, "error: %s\n", t.Error)
	}
	if t.Result != "" {
		fmt.Fprintf(&b, "result:\n%s\n", t.Result)
	}
	return strings.TrimSpace(b.String()), nil
}

func (m *taskManager) list() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.order) == 0 {
		return "(no background tasks)"
	}
	var b strings.Builder
	for _, id := range m.order {
		t := m.byID[id]
		fmt.Fprintf(&b, "- %s  status=%s  goal=%q\n", t.ID, t.Status, truncateTrace(t.Goal, 80))
	}
	return strings.TrimSpace(b.String())
}

func (m *taskManager) cancel(id string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.byID[id]
	if !ok {
		return "", fmt.Errorf("unknown task_id %q", id)
	}
	if t.Status != "running" {
		return fmt.Sprintf("task %s is already %s", id, t.Status), nil
	}
	t.Status = "cancelled"
	t.EndedAt = time.Now()
	t.cancel()
	return fmt.Sprintf("cancelled %s", id), nil
}

func (m *taskManager) runningSnapshot() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var lines []string
	for _, id := range m.order {
		t := m.byID[id]
		if t.Status == "running" {
			lines = append(lines, fmt.Sprintf("- %s: %s", t.ID, truncateTrace(t.Goal, 60)))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "Background tasks still running:\n" + strings.Join(lines, "\n")
}

// runSubagent is a nested, shorter agent loop that shares hands/gateway but not
// the parent session history. It cannot nest further background tasks.
func (a *agent) runSubagent(ctx context.Context, taskID, goal string, readonly bool) (string, error) {
	offered := a.r.offeredTools()
	var filtered []tools.Spec
	for _, s := range offered {
		if s.Kind == tools.KindControl {
			continue // no nested start_async_task / await from a subagent
		}
		if readonly && s.Mutates {
			continue
		}
		filtered = append(filtered, s)
	}
	if len(filtered) == 0 {
		return "", fmt.Errorf("no tools available for the subagent")
	}

	allowed := make(map[types.ToolName]bool, len(filtered))
	for _, s := range filtered {
		allowed[s.Name] = true
	}
	sub := &agent{
		r:         a.r,
		id:        a.id,
		meta:      a.meta,
		lease:     a.lease,
		history:   []llm.Message{{Role: llm.RoleSystem, Content: buildSystemPrompt(filtered) + "\n\nYou are a background subagent. Accomplish the goal, then give a concise final answer with no further tool calls."}},
		defs:      toolDefs(filtered),
		allowed:   allowed,
		jobs:      newAsyncJobs(),
		ephemeral: true, // private history; do not write the parent session log or complete it
	}
	if err := sub.userMessage(ctx, "Background task "+taskID+":\n"+goal, true); err != nil {
		return "", err
	}

	limit := a.r.Config.MaxIterations
	if limit > 8 {
		limit = 8
	}
	ctx, end := a.r.tracer().StartRun(ctx, langfuse.RunInfo{
		Name: "async-subagent", SessionID: a.id, Mode: ModeOllama,
		Input:    map[string]any{"task_id": taskID, "goal": goal},
		Metadata: map[string]string{"parent": "orchestrator"},
	})
	var runErr error
	defer func() { end(map[string]any{"task_id": taskID}, runErr) }()

	for sub.iter < limit {
		if err := ctx.Err(); err != nil {
			runErr = err
			return sub.lastAssistant(), err
		}
		if err := sub.deliverAsync(ctx); err != nil {
			runErr = err
			return sub.lastAssistant(), err
		}
		done, err := sub.step(ctx)
		if err != nil {
			runErr = err
			return sub.lastAssistant(), err
		}
		if done {
			_ = sub.finishPending(ctx)
			_ = sub.finish(ctx, sub.pendingFinal, false)
			return sub.lastAssistant(), nil
		}
	}
	_ = sub.finishPending(ctx)
	_ = sub.wrapUp(ctx)
	return sub.lastAssistant(), nil
}

func (a *agent) lastAssistant() string {
	for i := len(a.history) - 1; i >= 0; i-- {
		if a.history[i].Role == llm.RoleAssistant {
			return strings.TrimSpace(a.history[i].Content)
		}
	}
	return ""
}
