package harness

import (
	"context"

	"github.com/Moksh-10/agent-sandbox/types"
)

// The harness only knows the things it depends on through these small
// interfaces: the durable session, the hands that run sandbox tools, and the
// gateway that runs credentialed tools. The HTTP clients and the gateway package
// implement them; tests use in-memory fakes.

type Sessions interface {
	Get(ctx context.Context, id string) (types.Session, error)
	GetEvents(ctx context.Context, id string, after int) ([]types.SessionEvent, error)
	Emit(ctx context.Context, id, eventType string, payload any) error
	PutMeta(ctx context.Context, id string, meta types.Session) error
}

type Hands interface {
	Allocate(ctx context.Context, sessionID string) (types.SandboxSlot, error)
	Release(ctx context.Context, slot types.SandboxSlot)
	Execute(ctx context.Context, workerID string, call types.ToolCall) (types.ToolResult, error)
}

// Gateway runs tools that need credentials. Execute never returns a Go error;
// failures come back as results the model can read.
type Gateway interface {
	Has(name types.ToolName) bool
	Execute(ctx context.Context, call types.ToolCall) types.ToolResult
}

// Pinger is implemented by clients that can check their peer is reachable;
// /ready uses it.
type Pinger interface {
	Ping(ctx context.Context) error
}

// noGateway is used when no credentialed tools are configured.
type noGateway struct{}

func (noGateway) Has(types.ToolName) bool { return false }
func (noGateway) Execute(_ context.Context, c types.ToolCall) types.ToolResult {
	return types.ToolResult{CallID: c.ID, Name: c.Name, Error: "tool " + string(c.Name) + " is not configured on this server"}
}
