// Package tracing is a small distributed tracing implementation that speaks
// W3C trace context and exports over OTLP/HTTP with a JSON payload.
//
// It is hand-written for the reason the metrics registry is: both protocols are
// stable and narrow, and the alternative is the largest dependency this
// repository would carry. What that costs is everything the SDK does beyond the
// basics — automatic instrumentation, tail sampling, span links, metrics and
// log signals, and the exporter ecosystem. Spans here are placed by hand, at
// the boundaries that cross a process.
package tracing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"sync"
	"time"
)

// Kind mirrors the OTLP span kind enumeration. Only the values the platform
// produces are defined.
type Kind int

const (
	KindInternal Kind = 1
	KindServer   Kind = 2
	KindClient   Kind = 3
	KindProducer Kind = 4
	KindConsumer Kind = 5
)

// SpanContext identifies one span and travels between processes as a
// traceparent header.
type SpanContext struct {
	TraceID [16]byte
	SpanID  [8]byte
	// Sampled carries the sampling decision made at the root, so every process
	// in a trace agrees without re-deciding and producing a partial trace.
	Sampled bool
	// Remote marks a context extracted from a header rather than started here.
	Remote bool
}

func (c SpanContext) Valid() bool {
	return c.TraceID != [16]byte{} && c.SpanID != [8]byte{}
}

func (c SpanContext) TraceIDString() string { return hex.EncodeToString(c.TraceID[:]) }

func (c SpanContext) SpanIDString() string { return hex.EncodeToString(c.SpanID[:]) }

// Attr is one span attribute. Only strings, integers and booleans are used, so
// the value is kept in whichever field applies rather than an any.
type Attr struct {
	Key    string
	String string
	Int    int64
	Bool   bool
	kind   attrKind
}

type attrKind uint8

const (
	attrString attrKind = iota
	attrInt
	attrBool
)

func String(key, value string) Attr { return Attr{Key: key, String: value, kind: attrString} }

func Int(key string, value int64) Attr { return Attr{Key: key, Int: value, kind: attrInt} }

func Bool(key string, value bool) Attr { return Attr{Key: key, Bool: value, kind: attrBool} }

type Span struct {
	tracer  *Tracer
	context SpanContext
	parent  [8]byte
	name    string
	kind    Kind
	start   time.Time

	mu         sync.Mutex
	ended      bool
	end        time.Time
	attributes []Attr
	errMessage string
	failed     bool
}

// Context returns the span's identity, for injection into an outbound header
// or a queue row.
func (s *Span) Context() SpanContext {
	if s == nil {
		return SpanContext{}
	}
	return s.context
}

func (s *Span) SetAttributes(attrs ...Attr) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.attributes = append(s.attributes, attrs...)
}

// RecordError marks the span as failed. A nil error is ignored so callers can
// pass a result straight through.
func (s *Span) RecordError(err error) {
	if s == nil || err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.failed = true
	s.errMessage = err.Error()
}

// Fail marks the span as failed with a message, for outcomes that are errors
// without an error value — an upstream status, a denied request.
func (s *Span) Fail(message string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.failed = true
	s.errMessage = message
}

// End closes the span and hands it to the exporter. Calling it twice is
// harmless: deferred ends are easy to duplicate on paths that also end early.
func (s *Span) End() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	s.end = time.Now()
	s.mu.Unlock()
	if s.tracer != nil && s.context.Sampled {
		s.tracer.enqueue(s)
	}
}

type contextKey struct{}

// ContextWithSpan carries a span to the code that will become its children.
func ContextWithSpan(ctx context.Context, span *Span) context.Context {
	return context.WithValue(ctx, contextKey{}, span)
}

// SpanFromContext returns the active span, or nil when nothing is being traced.
// Every method on *Span tolerates nil, so callers do not test for it.
func SpanFromContext(ctx context.Context) *Span {
	span, _ := ctx.Value(contextKey{}).(*Span)
	return span
}

// SpanContextFromContext returns the active span's identity, whether it came
// from a local span or was extracted from an inbound header.
func SpanContextFromContext(ctx context.Context) SpanContext {
	if span := SpanFromContext(ctx); span != nil {
		return span.Context()
	}
	if remote, ok := ctx.Value(remoteKey{}).(SpanContext); ok {
		return remote
	}
	return SpanContext{}
}

// TraceIDFromContext is what the loggers use: a trace identifier on a log line
// is the cheapest way to get from one process's logs to another's.
func TraceIDFromContext(ctx context.Context) string {
	if spanContext := SpanContextFromContext(ctx); spanContext.Valid() {
		return spanContext.TraceIDString()
	}
	return ""
}

type remoteKey struct{}

// ContextWithRemoteSpanContext records an extracted parent for code that will
// start spans beneath it. It is separate from the active-span key so a process
// that is not sampling still propagates the identity it was given.
func ContextWithRemoteSpanContext(ctx context.Context, parent SpanContext) context.Context {
	if !parent.Valid() {
		return ctx
	}
	parent.Remote = true
	return context.WithValue(ctx, remoteKey{}, parent)
}

// Config describes where spans go and how many are kept.
type Config struct {
	// Endpoint is the OTLP/HTTP base, such as http://tempo:4318. Empty disables
	// tracing entirely: no spans are started and nothing is exported.
	Endpoint string
	// ServiceName distinguishes the Control Plane from the Worker in a trace.
	ServiceName    string
	ServiceVersion string
	// SampleRatio is the head sampling probability applied to traces started
	// here. A trace arriving with a decision already made keeps it.
	SampleRatio float64
	// Headers are sent with every export, for collectors that want an API key.
	Headers map[string]string
}

type Tracer struct {
	config   Config
	log      *slog.Logger
	exporter *exporter
}

// New builds a tracer. A disabled configuration returns nil, and every method
// on a nil *Tracer is a no-op, so callers never test for it.
func New(config Config, log *slog.Logger) *Tracer {
	if config.Endpoint == "" {
		log.Info("tracing disabled")
		return nil
	}
	if config.SampleRatio <= 0 {
		config.SampleRatio = 1
	}
	tracer := &Tracer{config: config, log: log}
	tracer.exporter = newExporter(config, log)
	log.Info("tracing enabled", "endpoint", config.Endpoint,
		"service", config.ServiceName, "sampleRatio", config.SampleRatio)
	return tracer
}

// Start begins a span. The returned context carries it, so anything called with
// that context becomes a child.
func (t *Tracer) Start(ctx context.Context, name string, kind Kind, attrs ...Attr) (context.Context, *Span) {
	if t == nil {
		return ctx, nil
	}
	parent := SpanContextFromContext(ctx)
	span := &Span{
		tracer: t, name: name, kind: kind, start: time.Now(),
		attributes: append([]Attr(nil), attrs...),
	}
	if parent.Valid() {
		span.context.TraceID = parent.TraceID
		span.parent = parent.SpanID
		// The root's decision is final. Re-deciding here would produce a trace
		// with holes in it, which is worse than not sampling it at all.
		span.context.Sampled = parent.Sampled
	} else {
		span.context.TraceID = newTraceID()
		span.context.Sampled = t.sample()
	}
	span.context.SpanID = newSpanID()
	return ContextWithSpan(ctx, span), span
}

// Shutdown flushes what has been recorded. Spans buffered at exit are the ones
// describing whatever the process was doing when it was asked to stop, which is
// usually what an operator wants to see.
func (t *Tracer) Shutdown(ctx context.Context) {
	if t == nil {
		return
	}
	t.exporter.shutdown(ctx)
}

func (t *Tracer) enqueue(span *Span) { t.exporter.enqueue(span) }

func (t *Tracer) sample() bool {
	if t.config.SampleRatio >= 1 {
		return true
	}
	// Uniform over the full range, taken from the same source as the trace
	// identifiers so there is one source of randomness to reason about.
	var buf [8]byte
	rand.Read(buf[:])
	value := float64(uint64(buf[0])<<56|uint64(buf[1])<<48|uint64(buf[2])<<40|
		uint64(buf[3])<<32|uint64(buf[4])<<24|uint64(buf[5])<<16|
		uint64(buf[6])<<8|uint64(buf[7])) / float64(1<<64)
	return value < t.config.SampleRatio
}

func newTraceID() [16]byte {
	var id [16]byte
	rand.Read(id[:])
	return id
}

func newSpanID() [8]byte {
	var id [8]byte
	rand.Read(id[:])
	return id
}
