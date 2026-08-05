package tracing

import (
	"context"
	"log/slog"
)

// logHandler stamps the active trace identifier onto every record logged with a
// context. It is what makes a log line in one process findable from a trace, and
// from a log line in another process — the cheapest half of tracing's value,
// available even when no collector is configured.
//
// Only the *Context logging methods carry a context, so a call site that uses
// slog.Logger.Info rather than InfoContext is simply not correlated. That is a
// property of slog, not something this handler can work around.
type logHandler struct {
	inner slog.Handler
}

// WrapLogHandler returns a handler that adds traceId where one is known.
func WrapLogHandler(inner slog.Handler) slog.Handler {
	return logHandler{inner: inner}
}

func (h logHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h logHandler) Handle(ctx context.Context, record slog.Record) error {
	if traceID := TraceIDFromContext(ctx); traceID != "" {
		record = record.Clone()
		record.AddAttrs(slog.String("traceId", traceID))
	}
	return h.inner.Handle(ctx, record)
}

func (h logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return logHandler{inner: h.inner.WithAttrs(attrs)}
}

func (h logHandler) WithGroup(name string) slog.Handler {
	return logHandler{inner: h.inner.WithGroup(name)}
}
