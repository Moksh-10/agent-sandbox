package langfuse

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type runInfoKey struct{}

// RunInfo describes one harness wake (one Langfuse trace).
type RunInfo struct {
	Name        string // e.g. "agent-wake"
	SessionID   string
	Mode        string // mock | ollama
	RequestID   string
	UserID      string
	Environment string
	Input       any
	Metadata    map[string]string
}

// GenerationInfo is one model call inside a run.
type GenerationInfo struct {
	Name            string
	Model           string
	ModelParameters map[string]any
	Input           any // usually message summary, not the full history
	Iteration       int
}

// GenerationResult closes a generation span.
type GenerationResult struct {
	Output           any
	PromptTokens     int
	CompletionTokens int
	Err              error
}

// ToolInfo is one tool invocation inside a run.
type ToolInfo struct {
	Name      string
	CallID    string
	Kind      string // sandbox | gateway
	Arguments any
}

// ToolResult closes a tool span.
type ToolResult struct {
	Output string
	Error  string
}

// EndFunc finishes a span. Always call it (defer), even on early returns.
type EndFunc func(output any, err error)

// StartRun opens the root agent observation for a wake. Session/mode attributes
// are stored on the context so nested generations and tools inherit them.
func (c *Client) StartRun(ctx context.Context, info RunInfo) (context.Context, EndFunc) {
	if !c.Enabled() {
		return ctx, func(any, error) {}
	}
	if info.Name == "" {
		info.Name = "agent-wake"
	}
	ctx = context.WithValue(ctx, runInfoKey{}, info)

	ctx, span := c.tracer.Start(ctx, info.Name, trace.WithAttributes(
		append(runAttrs(info),
			attribute.String(attrObsType, "agent"),
		)...,
	))
	setObservationIO(span, info.Input, nil)

	return ctx, func(output any, err error) {
		defer recoverTracing("EndRun")
		if output != nil {
			setObservationIO(span, nil, output)
		}
		if err != nil {
			setError(span, err)
		} else {
			setOK(span)
		}
		span.End()
	}
}

// StartGeneration opens a generation observation nested under the current run.
func (c *Client) StartGeneration(ctx context.Context, info GenerationInfo) (context.Context, func(GenerationResult)) {
	if !c.Enabled() {
		return ctx, func(GenerationResult) {}
	}
	if info.Name == "" {
		info.Name = "llm-call"
	}
	attrs := append(inheritRunAttrs(ctx),
		attribute.String(attrObsType, "generation"),
		attribute.String(attrGenAIOperationName, "chat"),
		attribute.String(attrGenAISystem, "ollama"),
	)
	if info.Model != "" {
		attrs = append(attrs,
			attribute.String(attrObsModel, info.Model),
			attribute.String(attrGenAIModel, info.Model),
		)
	}
	if info.Iteration > 0 {
		attrs = append(attrs, attribute.Int("langfuse.observation.metadata.iteration", info.Iteration))
	}
	if len(info.ModelParameters) > 0 {
		if b, err := json.Marshal(info.ModelParameters); err == nil {
			attrs = append(attrs, attribute.String(attrModelParams, string(b)))
		}
	}

	ctx, span := c.tracer.Start(ctx, info.Name, trace.WithAttributes(attrs...))
	setObservationIO(span, info.Input, nil)

	return ctx, func(res GenerationResult) {
		defer recoverTracing("EndGeneration")
		if res.Output != nil {
			setObservationIO(span, nil, res.Output)
		}
		if res.PromptTokens > 0 || res.CompletionTokens > 0 {
			usage, _ := json.Marshal(map[string]int{
				"input":  res.PromptTokens,
				"output": res.CompletionTokens,
			})
			span.SetAttributes(
				attribute.String(attrUsageDetails, string(usage)),
				attribute.Int(attrGenAIInputTokens, res.PromptTokens),
				attribute.Int(attrGenAIOutputTokens, res.CompletionTokens),
			)
		}
		if res.Err != nil {
			setError(span, res.Err)
		} else {
			setOK(span)
		}
		span.End()
	}
}

// StartTool opens a tool observation nested under the current run.
func (c *Client) StartTool(ctx context.Context, info ToolInfo) (context.Context, func(ToolResult)) {
	if !c.Enabled() {
		return ctx, func(ToolResult) {}
	}
	name := info.Name
	if name == "" {
		name = "tool"
	}
	attrs := append(inheritRunAttrs(ctx),
		attribute.String(attrObsType, "tool"),
		attribute.String("langfuse.observation.metadata.tool_name", info.Name),
	)
	if info.CallID != "" {
		attrs = append(attrs, attribute.String("langfuse.observation.metadata.call_id", info.CallID))
	}
	if info.Kind != "" {
		attrs = append(attrs, attribute.String("langfuse.observation.metadata.kind", info.Kind))
	}

	ctx, span := c.tracer.Start(ctx, name, trace.WithAttributes(attrs...))
	setObservationIO(span, info.Arguments, nil)

	return ctx, func(res ToolResult) {
		defer recoverTracing("EndTool")
		out := map[string]any{}
		if res.Output != "" {
			out["output"] = truncate(res.Output, maxPayloadBytes)
		}
		if res.Error != "" {
			out["error"] = res.Error
			setError(span, fmt.Errorf("%s", res.Error))
		} else {
			setOK(span)
		}
		if len(out) > 0 {
			setObservationIO(span, nil, out)
		}
		span.End()
	}
}

func inheritRunAttrs(ctx context.Context) []attribute.KeyValue {
	info, _ := ctx.Value(runInfoKey{}).(RunInfo)
	if info.SessionID == "" {
		return nil
	}
	return runAttrs(info)
}

func recoverTracing(op string) {
	if r := recover(); r != nil {
		slog.Default().Error("panic in langfuse tracing (recovered)", "operation", op, "error", r)
	}
}
