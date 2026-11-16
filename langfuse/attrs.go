package langfuse

import (
	"encoding/json"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// Attribute names Langfuse maps from OTLP spans. Prefer these over inventing
// our own: see https://langfuse.com/integrations/native/opentelemetry
const (
	attrObsType      = "langfuse.observation.type"
	attrObsInput     = "langfuse.observation.input"
	attrObsOutput    = "langfuse.observation.output"
	attrObsLevel     = "langfuse.observation.level"
	attrObsStatusMsg = "langfuse.observation.status_message"
	attrObsModel     = "langfuse.observation.model.name"
	attrModelParams  = "langfuse.observation.model.parameters"
	attrUsageDetails = "langfuse.observation.usage_details"

	attrSessionID   = "langfuse.session.id"
	attrTraceName   = "langfuse.trace.name"
	attrUserID      = "langfuse.user.id"
	attrEnvironment = "langfuse.environment"

	attrGenAIModel         = "gen_ai.request.model"
	attrGenAIInputTokens   = "gen_ai.usage.input_tokens"
	attrGenAIOutputTokens  = "gen_ai.usage.output_tokens"
	attrGenAIOperationName = "gen_ai.operation.name"
	attrGenAISystem        = "gen_ai.system"
)

// How much of a tool result / prompt we keep on a span. Full text stays in the
// session log; Langfuse only needs enough to debug.
const maxPayloadBytes = 12_000

func jsonAttr(v any) string {
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return truncate(string(b), maxPayloadBytes)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…[truncated]"
}

func setObservationIO(span trace.Span, input, output any) {
	if s := jsonAttr(input); s != "" {
		span.SetAttributes(attribute.String(attrObsInput, s))
	}
	if s := jsonAttr(output); s != "" {
		span.SetAttributes(attribute.String(attrObsOutput, s))
	}
}

func setError(span trace.Span, err error) {
	if err == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
	span.SetAttributes(
		attribute.String(attrObsLevel, "ERROR"),
		attribute.String(attrObsStatusMsg, truncate(err.Error(), 500)),
	)
}

func setOK(span trace.Span) {
	span.SetStatus(codes.Ok, "")
	span.SetAttributes(attribute.String(attrObsLevel, "DEFAULT"))
}

func runAttrs(info RunInfo) []attribute.KeyValue {
	attrs := []attribute.KeyValue{
		attribute.String(attrSessionID, info.SessionID),
		attribute.String(attrTraceName, info.Name),
		attribute.String("langfuse.trace.metadata.mode", info.Mode),
		attribute.String("langfuse.trace.metadata.service", "harness"),
		attribute.String("langfuse.observation.metadata.mode", info.Mode),
		attribute.String("langfuse.observation.metadata.service", "harness"),
	}
	if info.RequestID != "" {
		attrs = append(attrs,
			attribute.String("langfuse.trace.metadata.request_id", info.RequestID),
			attribute.String("langfuse.observation.metadata.request_id", info.RequestID),
		)
	}
	if info.UserID != "" {
		attrs = append(attrs, attribute.String(attrUserID, info.UserID))
	}
	if info.Environment != "" {
		attrs = append(attrs, attribute.String(attrEnvironment, info.Environment))
	}
	for k, v := range info.Metadata {
		if k == "" || v == "" {
			continue
		}
		attrs = append(attrs,
			attribute.String("langfuse.trace.metadata."+k, v),
			attribute.String("langfuse.observation.metadata."+k, v),
		)
	}
	return attrs
}
