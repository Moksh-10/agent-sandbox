package harness

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Moksh-10/agent-sandbox/tools"
	"github.com/Moksh-10/agent-sandbox/types"
)

// asyncJob is one tool call started without blocking the agent loop.
type asyncJob struct {
	Call      types.ToolCall
	StartedAt time.Time

	mu        sync.Mutex
	result    types.ToolResult
	finished  bool
	delivered bool // real result has been shown to the model
	done      chan struct{}
}

// asyncJobs tracks in-flight async tool calls for one agent run.
type asyncJobs struct {
	mu    sync.Mutex
	byID  map[string]*asyncJob
	order []string
}

func newAsyncJobs() *asyncJobs {
	return &asyncJobs{byID: map[string]*asyncJob{}}
}

func (j *asyncJobs) start(call types.ToolCall, run func() types.ToolResult) types.ToolResult {
	job := &asyncJob{
		Call:      call,
		StartedAt: time.Now(),
		done:      make(chan struct{}),
	}
	j.mu.Lock()
	j.byID[call.ID] = job
	j.order = append(j.order, call.ID)
	j.mu.Unlock()

	go func() {
		res := run()
		if res.CallID == "" {
			res.CallID = call.ID
		}
		if res.Name == "" {
			res.Name = call.Name
		}
		job.mu.Lock()
		job.result = res
		job.finished = true
		close(job.done)
		job.mu.Unlock()
	}()

	return types.ToolResult{
		CallID:    call.ID,
		Name:      call.Name,
		Output:    asyncStartedText(call),
		StartedAt: job.StartedAt,
	}
}

func asyncStartedText(call types.ToolCall) string {
	return fmt.Sprintf("status: running\nasync: true\ncall_id: %s\ntool: %s\nThe real result will be injected before your next model step, or call await_tools.", call.ID, call.Name)
}

func isAsyncPlaceholder(res types.ToolResult) bool {
	return strings.HasPrefix(res.Output, "status: running\nasync: true\n")
}

// takeReady returns finished jobs whose real output has not yet been shown.
func (j *asyncJobs) takeReady() []types.ToolResult {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []types.ToolResult
	for _, id := range j.order {
		job := j.byID[id]
		if job == nil {
			continue
		}
		job.mu.Lock()
		if job.finished && !job.delivered {
			job.delivered = true
			out = append(out, job.result)
		}
		job.mu.Unlock()
	}
	return out
}

// await blocks until the named jobs (or all unfinished ones) finish.
func (j *asyncJobs) await(ctx context.Context, ids []string, timeout time.Duration) ([]types.ToolResult, error) {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	deadline, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	targets := j.selectJobs(ids)
	if len(targets) == 0 {
		return nil, nil
	}

	var out []types.ToolResult
	for _, job := range targets {
		select {
		case <-deadline.Done():
			return out, fmt.Errorf("timed out waiting for async tool %s", job.Call.ID)
		case <-job.done:
		}
		job.mu.Lock()
		if !job.delivered {
			job.delivered = true
			out = append(out, job.result)
		} else {
			out = append(out, job.result)
		}
		job.mu.Unlock()
	}
	return out, nil
}

func (j *asyncJobs) selectJobs(ids []string) []*asyncJob {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []*asyncJob
	if len(ids) == 0 {
		for _, id := range j.order {
			job := j.byID[id]
			if job == nil {
				continue
			}
			job.mu.Lock()
			need := !job.finished || !job.delivered
			job.mu.Unlock()
			if need {
				out = append(out, job)
			}
		}
		return out
	}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if job := j.byID[id]; job != nil {
			out = append(out, job)
		}
	}
	return out
}

func (j *asyncJobs) list() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.order) == 0 {
		return "(no async tool jobs)"
	}
	var b strings.Builder
	for _, id := range j.order {
		job := j.byID[id]
		job.mu.Lock()
		status := "running"
		switch {
		case job.finished && job.delivered:
			status = "delivered"
		case job.finished:
			status = "completed"
		}
		if job.finished && job.result.Error != "" {
			status = "error"
		}
		fmt.Fprintf(&b, "- %s  tool=%s  status=%s  started=%s\n", id, job.Call.Name, status, job.StartedAt.Format(time.RFC3339))
		job.mu.Unlock()
	}
	return strings.TrimSpace(b.String())
}

func (j *asyncJobs) runningCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := 0
	for _, job := range j.byID {
		job.mu.Lock()
		if !job.finished {
			n++
		}
		job.mu.Unlock()
	}
	return n
}

func parseCallIDs(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func isAsyncTool(name types.ToolName) bool {
	s, ok := tools.Lookup(name)
	return ok && s.Async
}

func wantsAsync(c types.ToolCall) bool {
	switch strings.ToLower(strings.TrimSpace(c.Arguments["async"])) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
