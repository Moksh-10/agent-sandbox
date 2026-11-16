// Package langfuse sends agent traces to Langfuse Cloud over OpenTelemetry
// OTLP/HTTP. Go has no official Langfuse SDK; Cloud's legacy /api/public/ingestion
// path is being retired, so this talks to /api/public/otel instead.
//
// Tracing is optional: when keys are unset, New returns a no-op client and the
// harness calls are free. Failures never block the agent loop.
package langfuse

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// Client owns an isolated TracerProvider that exports only to Langfuse.
// It does not touch the global OpenTelemetry provider.
type Client struct {
	cfg     Config
	log     *slog.Logger
	tp      *sdktrace.TracerProvider
	tracer  trace.Tracer
	enabled bool

	mu     sync.Mutex
	closed bool
}

// New builds a client. cfg.Enabled() false → no-op tracer, Shutdown is a no-op.
func New(cfg Config, log *slog.Logger) (*Client, error) {
	if log == nil {
		log = slog.Default()
	}
	c := &Client{cfg: cfg, log: log, tracer: noop.NewTracerProvider().Tracer("langfuse")}
	if !cfg.Enabled() {
		return c, nil
	}

	endpoint, insecure, err := otlpEndpoint(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	auth := base64.StdEncoding.EncodeToString([]byte(cfg.PublicKey + ":" + cfg.SecretKey))
	opts := []otlptracehttp.Option{
		otlptracehttp.WithEndpoint(endpoint),
		otlptracehttp.WithURLPath("/api/public/otel/v1/traces"),
		otlptracehttp.WithHeaders(map[string]string{
			"Authorization":                "Basic " + auth,
			"x-langfuse-ingestion-version": "4",
		}),
		otlptracehttp.WithTimeout(10 * time.Second),
	}
	if insecure {
		opts = append(opts, otlptracehttp.WithInsecure())
	}

	exp, err := otlptracehttp.New(context.Background(), opts...)
	if err != nil {
		return nil, fmt.Errorf("langfuse otlp exporter: %w", err)
	}

	res, err := resource.Merge(
		resource.Default(),
		resource.NewWithAttributes(
			semconv.SchemaURL,
			semconv.ServiceName("sb-agent-harness"),
			semconv.ServiceVersion("0.1.0"),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("langfuse resource: %w", err)
	}

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp,
			sdktrace.WithBatchTimeout(2*time.Second),
			sdktrace.WithMaxExportBatchSize(64),
		),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)
	c.tp = tp
	c.tracer = tp.Tracer("sb-agent/langfuse")
	c.enabled = true
	log.Info("langfuse tracing enabled", "base_url", cfg.BaseURL)
	return c, nil
}

// Enabled reports whether spans will be exported.
func (c *Client) Enabled() bool {
	return c != nil && c.enabled
}

// Flush forces a batch export. Safe on a no-op client.
func (c *Client) Flush(ctx context.Context) error {
	if c == nil || c.tp == nil {
		return nil
	}
	return c.tp.ForceFlush(ctx)
}

// Shutdown flushes and stops the exporter. Idempotent.
func (c *Client) Shutdown(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.tp == nil {
		c.closed = true
		return nil
	}
	c.closed = true
	return c.tp.Shutdown(ctx)
}

// otlpEndpoint turns https://cloud.langfuse.com into host:port for the OTLP HTTP
// exporter (scheme is controlled separately via WithInsecure).
func otlpEndpoint(base string) (host string, insecure bool, err error) {
	u := strings.TrimRight(base, "/")
	switch {
	case strings.HasPrefix(u, "https://"):
		return strings.TrimPrefix(u, "https://"), false, nil
	case strings.HasPrefix(u, "http://"):
		return strings.TrimPrefix(u, "http://"), true, nil
	default:
		return "", false, fmt.Errorf("unsupported LANGFUSE_BASE_URL %q", base)
	}
}
