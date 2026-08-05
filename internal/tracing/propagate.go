package tracing

import (
	"context"
	"encoding/hex"
	"net/http"
	"strings"
)

// TraceparentHeader is the W3C trace context header. It is the only field the
// platform propagates: tracestate carries vendor data this implementation has
// nothing to put in, and forwarding it unchanged would imply support it does
// not have.
const TraceparentHeader = "traceparent"

// version00 is the only traceparent version defined. A later version must be
// parsed for its first four fields and otherwise tolerated, which is what
// ParseTraceparent does.
const version00 = "00"

// FormatTraceparent renders a context for an outbound header or a queue row.
// An invalid context renders as the empty string, which callers must not send.
func FormatTraceparent(spanContext SpanContext) string {
	if !spanContext.Valid() {
		return ""
	}
	flags := "00"
	if spanContext.Sampled {
		flags = "01"
	}
	return version00 + "-" + spanContext.TraceIDString() + "-" +
		spanContext.SpanIDString() + "-" + flags
}

// ParseTraceparent reads a header into a context. Anything malformed yields an
// invalid context rather than an error: a broken header from another system is
// a reason to start a new trace, not to fail a request.
func ParseTraceparent(value string) SpanContext {
	parts := strings.Split(strings.TrimSpace(value), "-")
	if len(parts) < 4 {
		return SpanContext{}
	}
	if len(parts[0]) != 2 || parts[0] == "ff" {
		return SpanContext{}
	}
	// A future version may append fields; the first four keep this meaning.
	if parts[0] == version00 && len(parts) != 4 {
		return SpanContext{}
	}
	traceID, err := hex.DecodeString(parts[1])
	if err != nil || len(traceID) != 16 {
		return SpanContext{}
	}
	spanID, err := hex.DecodeString(parts[2])
	if err != nil || len(spanID) != 8 {
		return SpanContext{}
	}
	flags, err := hex.DecodeString(parts[3])
	if err != nil || len(flags) != 1 {
		return SpanContext{}
	}
	var parsed SpanContext
	copy(parsed.TraceID[:], traceID)
	copy(parsed.SpanID[:], spanID)
	parsed.Sampled = flags[0]&1 == 1
	parsed.Remote = true
	// An all-zero identifier is well-formed and meaningless.
	if !parsed.Valid() {
		return SpanContext{}
	}
	return parsed
}

// Inject writes the active context onto an outbound request. It is a no-op
// when nothing is being traced, so it can be called unconditionally.
func Inject(ctx context.Context, header http.Header) {
	if traceparent := Traceparent(ctx); traceparent != "" {
		header.Set(TraceparentHeader, traceparent)
	}
}

// Traceparent renders the active context for anywhere a header is not the
// carrier — a queue row, a container environment variable, a NATS header.
func Traceparent(ctx context.Context) string {
	return FormatTraceparent(SpanContextFromContext(ctx))
}

// Extract reads an inbound header into the context, so spans started next
// continue the caller's trace.
func Extract(ctx context.Context, header http.Header) context.Context {
	return ContextWithRemoteSpanContext(ctx, ParseTraceparent(header.Get(TraceparentHeader)))
}

// ExtractString is Extract for carriers that are not HTTP headers.
func ExtractString(ctx context.Context, traceparent string) context.Context {
	return ContextWithRemoteSpanContext(ctx, ParseTraceparent(traceparent))
}
