package langfuse

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func quiet() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testClient(t *testing.T) (*Client, *tracetest.InMemoryExporter) {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	c := &Client{
		enabled: true,
		tp:      tp,
		tracer:  tp.Tracer("test"),
		log:     quiet(),
	}
	return c, exp
}

func TestNoopWhenKeysMissing(t *testing.T) {
	c, err := New(Config{}, quiet())
	if err != nil {
		t.Fatal(err)
	}
	if c.Enabled() {
		t.Fatal("expected disabled client")
	}
	ctx, end := c.StartRun(context.Background(), RunInfo{SessionID: "s1", Mode: "mock"})
	end(nil, nil)
	_, endGen := c.StartGeneration(ctx, GenerationInfo{Name: "g"})
	endGen(GenerationResult{})
	_, endTool := c.StartTool(ctx, ToolInfo{Name: "read_file"})
	endTool(ToolResult{})
}

func TestConfigFromEnvRequiresBothKeys(t *testing.T) {
	t.Setenv("LANGFUSE_PUBLIC_KEY", "pk")
	t.Setenv("LANGFUSE_SECRET_KEY", "")
	if _, err := ConfigFromEnv(); err == nil {
		t.Fatal("want error when only public key is set")
	}
	t.Setenv("LANGFUSE_SECRET_KEY", "sk")
	t.Setenv("LANGFUSE_BASE_URL", "not-a-url")
	if _, err := ConfigFromEnv(); err == nil {
		t.Fatal("want error for bad base URL")
	}
	t.Setenv("LANGFUSE_BASE_URL", "https://us.cloud.langfuse.com")
	cfg, err := ConfigFromEnv()
	if err != nil || !cfg.Enabled() || cfg.BaseURL != "https://us.cloud.langfuse.com" {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
}

func TestRunGenerationAndToolNest(t *testing.T) {
	c, exp := testClient(t)

	ctx, endRun := c.StartRun(context.Background(), RunInfo{
		Name: "agent-wake", SessionID: "sess-1", Mode: "ollama", RequestID: "req-9",
		Input: map[string]any{"user_message": "hello"},
	})
	gctx, endGen := c.StartGeneration(ctx, GenerationInfo{
		Name: "llm-round-1", Model: "qwen3", Iteration: 1,
		Input:           map[string]any{"message_count": 2},
		ModelParameters: map[string]any{"temperature": 0},
	})
	endGen(GenerationResult{
		Output:       map[string]any{"content": "hi", "tool_calls": 1},
		PromptTokens: 10, CompletionTokens: 4,
	})
	_, endTool := c.StartTool(gctx, ToolInfo{
		Name: "list_dir", CallID: "c1", Kind: "sandbox",
		Arguments: map[string]any{"path": "."},
	})
	endTool(ToolResult{Output: "a.go\nb.go"})
	endRun(map[string]any{"status": "completed"}, nil)

	spans := exp.GetSpans()
	if len(spans) != 3 {
		t.Fatalf("spans = %d, want 3 (agent + generation + tool)", len(spans))
	}

	byName := map[string]tracetest.SpanStub{}
	for _, s := range spans {
		byName[s.Name] = s
	}
	agent, ok := byName["agent-wake"]
	if !ok {
		t.Fatalf("missing agent span: %v", names(spans))
	}
	gen, ok := byName["llm-round-1"]
	if !ok {
		t.Fatalf("missing generation span: %v", names(spans))
	}
	tool, ok := byName["list_dir"]
	if !ok {
		t.Fatalf("missing tool span: %v", names(spans))
	}

	if got := attrString(agent, attrObsType); got != "agent" {
		t.Fatalf("agent type = %q", got)
	}
	if got := attrString(agent, attrSessionID); got != "sess-1" {
		t.Fatalf("session = %q", got)
	}
	if !strings.Contains(attrString(agent, attrObsInput), "hello") {
		t.Fatalf("agent input = %q", attrString(agent, attrObsInput))
	}

	if got := attrString(gen, attrObsType); got != "generation" {
		t.Fatalf("generation type = %q", got)
	}
	if got := attrString(gen, attrObsModel); got != "qwen3" {
		t.Fatalf("model = %q", got)
	}
	if got := attrInt(gen, attrGenAIInputTokens); got != 10 {
		t.Fatalf("input tokens = %d", got)
	}
	if gen.Parent.SpanID() != agent.SpanContext.SpanID() {
		t.Fatal("generation should nest under agent")
	}

	if got := attrString(tool, attrObsType); got != "tool" {
		t.Fatalf("tool type = %q", got)
	}
	if tool.Parent.SpanID() != gen.SpanContext.SpanID() {
		t.Fatal("tool should nest under the generation span")
	}
	if !strings.Contains(attrString(tool, attrObsOutput), "a.go") {
		t.Fatalf("tool output = %q", attrString(tool, attrObsOutput))
	}
}

func TestToolErrorMarksSpan(t *testing.T) {
	c, exp := testClient(t)
	ctx, endRun := c.StartRun(context.Background(), RunInfo{SessionID: "s", Mode: "mock"})
	_, endTool := c.StartTool(ctx, ToolInfo{Name: "shell", Kind: "sandbox"})
	endTool(ToolResult{Error: "exit 1"})
	endRun(nil, nil)

	var tool tracetest.SpanStub
	for _, s := range exp.GetSpans() {
		if s.Name == "shell" {
			tool = s
		}
	}
	if attrString(tool, attrObsLevel) != "ERROR" {
		t.Fatalf("level = %q", attrString(tool, attrObsLevel))
	}
	if tool.Status.Code.String() != "Error" {
		t.Fatalf("otel status = %v", tool.Status)
	}
}

func TestTruncatePayload(t *testing.T) {
	big := strings.Repeat("x", maxPayloadBytes+100)
	if got := truncate(big, maxPayloadBytes); len(got) <= maxPayloadBytes || !strings.HasSuffix(got, "…[truncated]") {
		t.Fatalf("truncate length = %d", len(got))
	}
}

func TestOtLPEndpointParsing(t *testing.T) {
	host, insecure, err := otlpEndpoint("https://cloud.langfuse.com/")
	if err != nil || host != "cloud.langfuse.com" || insecure {
		t.Fatalf("https: %q %v %v", host, insecure, err)
	}
	host, insecure, err = otlpEndpoint("http://localhost:3000")
	if err != nil || host != "localhost:3000" || !insecure {
		t.Fatalf("http: %q %v %v", host, insecure, err)
	}
}

func TestShutdownIdempotent(t *testing.T) {
	c, _ := testClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func names(spans tracetest.SpanStubs) []string {
	out := make([]string, len(spans))
	for i, s := range spans {
		out[i] = s.Name
	}
	return out
}

func attrString(s tracetest.SpanStub, key string) string {
	for _, a := range s.Attributes {
		if string(a.Key) == key {
			return a.Value.AsString()
		}
	}
	return ""
}

func attrInt(s tracetest.SpanStub, key string) int {
	for _, a := range s.Attributes {
		if string(a.Key) == key {
			return int(a.Value.AsInt64())
		}
	}
	return 0
}
