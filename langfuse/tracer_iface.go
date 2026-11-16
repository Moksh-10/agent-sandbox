package langfuse

import "context"

// Tracer is what the harness depends on. *Client implements it; tests use a no-op.
type Tracer interface {
	Enabled() bool
	StartRun(ctx context.Context, info RunInfo) (context.Context, EndFunc)
	StartGeneration(ctx context.Context, info GenerationInfo) (context.Context, func(GenerationResult))
	StartTool(ctx context.Context, info ToolInfo) (context.Context, func(ToolResult))
}

// Noop is a Tracer that records nothing.
type Noop struct{}

func (Noop) Enabled() bool { return false }
func (Noop) StartRun(ctx context.Context, _ RunInfo) (context.Context, EndFunc) {
	return ctx, func(any, error) {}
}
func (Noop) StartGeneration(ctx context.Context, _ GenerationInfo) (context.Context, func(GenerationResult)) {
	return ctx, func(GenerationResult) {}
}
func (Noop) StartTool(ctx context.Context, _ ToolInfo) (context.Context, func(ToolResult)) {
	return ctx, func(ToolResult) {}
}

// Ensure *Client satisfies Tracer.
var _ Tracer = (*Client)(nil)
var _ Tracer = Noop{}
