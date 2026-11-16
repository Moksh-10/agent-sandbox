package dispatch

import (
	"context"
	"time"

	"github.com/Moksh-10/agent-sandbox/types"
)

// Hands routes execute(name, input) to a sandbox worker via outbound poll.
type Hands struct {
	D       *Dispatcher
	Timeout time.Duration
}

func NewHands(d *Dispatcher, timeout time.Duration) *Hands {
	return &Hands{D: d, Timeout: timeout}
}

func (h *Hands) Execute(ctx context.Context, workerID string, call types.ToolCall) (types.ToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, h.Timeout)
	defer cancel()
	start := time.Now()
	res, err := h.D.Submit(ctx, workerID, call)
	if err != nil {
		return types.ToolResult{}, err
	}
	if res.StartedAt.IsZero() {
		res.StartedAt = start
	}
	if res.EndedAt.IsZero() {
		res.EndedAt = time.Now()
	}
	res.SandboxID = workerID
	return res, nil
}
