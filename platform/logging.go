package platform

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
)

type sessionKey struct{}

// WithSession tags a context with a session id; log lines made with that
// context then carry it automatically.
func WithSession(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, sessionKey{}, id)
}

func SessionID(ctx context.Context) string {
	id, _ := ctx.Value(sessionKey{}).(string)
	return id
}

// NewLogger builds the process logger every service uses, so logs look the same
// everywhere: one JSON object per line with a service name, a level you can
// change (LOG_LEVEL=debug|info|warn|error, default info), and request/session
// ids added automatically from the context. LOG_FORMAT=text is easier to read
// while developing.
func NewLogger(service string) *slog.Logger {
	return newLogger(service, os.Stdout, os.Getenv("LOG_LEVEL"), os.Getenv("LOG_FORMAT"))
}

func newLogger(service string, w io.Writer, level, format string) *slog.Logger {
	var lvl slog.Level
	badLevel := false
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", "info":
		lvl = slog.LevelInfo
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl, badLevel = slog.LevelInfo, true
	}

	opts := &slog.HandlerOptions{Level: lvl, ReplaceAttr: redact}
	var h slog.Handler
	if strings.EqualFold(format, "text") {
		h = slog.NewTextHandler(w, opts)
	} else {
		h = slog.NewJSONHandler(w, opts)
	}
	log := slog.New(ctxHandler{h}).With("service", service)
	if badLevel {
		log.Warn("unknown LOG_LEVEL, using info", "value", level)
	}
	return log
}

// sensitiveKeys are attribute names whose values must never be logged, in case a
// token or key ends up in a log call by mistake.
var sensitiveKeys = []string{"token", "secret", "password", "passwd", "authorization", "api_key", "apikey", "cookie"}

func redact(_ []string, a slog.Attr) slog.Attr {
	k := strings.ToLower(a.Key)
	for _, s := range sensitiveKeys {
		if strings.Contains(k, s) {
			return slog.String(a.Key, "[redacted]")
		}
	}
	return a
}

// ctxHandler adds request_id and session ids from the context.
type ctxHandler struct{ slog.Handler }

func (h ctxHandler) Handle(ctx context.Context, r slog.Record) error {
	have := map[string]bool{}
	r.Attrs(func(a slog.Attr) bool { have[a.Key] = true; return true })
	if id := RequestID(ctx); id != "" && !have["request_id"] {
		r.AddAttrs(slog.String("request_id", id))
	}
	if id := SessionID(ctx); id != "" && !have["session"] {
		r.AddAttrs(slog.String("session", id))
	}
	return h.Handler.Handle(ctx, r)
}

func (h ctxHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return ctxHandler{h.Handler.WithAttrs(attrs)}
}

func (h ctxHandler) WithGroup(name string) slog.Handler {
	return ctxHandler{h.Handler.WithGroup(name)}
}
