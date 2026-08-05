package tracing

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// collector stands in for an OTLP endpoint and keeps what was posted to it.
type collector struct {
	server *httptest.Server

	mu       sync.Mutex
	payloads []otlpPayload
	received chan struct{}
}

func newCollector(t *testing.T) *collector {
	t.Helper()
	c := &collector{received: make(chan struct{}, 64)}
	c.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload otlpPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		c.mu.Lock()
		c.payloads = append(c.payloads, payload)
		c.mu.Unlock()
		c.received <- struct{}{}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(c.server.Close)
	return c
}

func (c *collector) spans() []otlpSpan {
	c.mu.Lock()
	defer c.mu.Unlock()
	var spans []otlpSpan
	for _, payload := range c.payloads {
		for _, resource := range payload.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				spans = append(spans, scope.Spans...)
			}
		}
	}
	return spans
}

func (c *collector) resourceAttributes() []otlpAttribute {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.payloads) == 0 || len(c.payloads[0].ResourceSpans) == 0 {
		return nil
	}
	return c.payloads[0].ResourceSpans[0].Resource.Attributes
}

func testTracer(t *testing.T, c *collector) *Tracer {
	t.Helper()
	return New(Config{
		Endpoint: c.server.URL, ServiceName: "control-plane",
		ServiceVersion: "test", SampleRatio: 1,
	}, slog.New(slog.DiscardHandler))
}

// flush ends the tracer and waits for the export the shutdown triggers.
func flush(t *testing.T, tracer *Tracer, c *collector) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tracer.Shutdown(ctx)
	select {
	case <-c.received:
	case <-time.After(5 * time.Second):
		t.Fatal("the collector never received an export")
	}
}

func TestTraceparentRoundTrip(t *testing.T) {
	original := SpanContext{Sampled: true}
	copy(original.TraceID[:], []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
	copy(original.SpanID[:], []byte{1, 2, 3, 4, 5, 6, 7, 8})

	header := FormatTraceparent(original)
	if header != "00-0102030405060708090a0b0c0d0e0f10-0102030405060708-01" {
		t.Fatalf("traceparent = %q", header)
	}
	parsed := ParseTraceparent(header)
	if parsed.TraceID != original.TraceID || parsed.SpanID != original.SpanID || !parsed.Sampled {
		t.Fatalf("round trip lost data: %+v", parsed)
	}
	if !parsed.Remote {
		t.Fatal("a parsed context must be marked remote")
	}
}

func TestUnsampledFlagRoundTrips(t *testing.T) {
	var spanContext SpanContext
	spanContext.TraceID[0], spanContext.SpanID[0] = 1, 1
	if parsed := ParseTraceparent(FormatTraceparent(spanContext)); parsed.Sampled {
		t.Fatal("an unsampled context parsed as sampled")
	}
}

// A malformed header from another system is a reason to start a new trace, not
// to fail the request that carried it.
func TestMalformedTraceparentIsIgnored(t *testing.T) {
	for _, header := range []string{
		"", "garbage", "00-abc-def-01",
		"00-0102030405060708090a0b0c0d0e0f10-0102030405060708", // too few fields
		"00-0102030405060708090a0b0c0d0e0f10-0102030405060708-01-extra",
		"ff-0102030405060708090a0b0c0d0e0f10-0102030405060708-01", // forbidden version
		"00-00000000000000000000000000000000-0102030405060708-01", // zero trace id
		"00-0102030405060708090a0b0c0d0e0f10-0000000000000000-01", // zero span id
		"00-0102030405060708090a0b0c0d0e0f1-0102030405060708-01",  // odd length
	} {
		if parsed := ParseTraceparent(header); parsed.Valid() {
			t.Fatalf("%q parsed as valid: %+v", header, parsed)
		}
	}
}

// A version this implementation does not know still carries the four fields it
// does know, so it must be honoured rather than dropped.
func TestFutureVersionIsAccepted(t *testing.T) {
	parsed := ParseTraceparent("01-0102030405060708090a0b0c0d0e0f10-0102030405060708-01-something")
	if !parsed.Valid() || !parsed.Sampled {
		t.Fatalf("a future version was rejected: %+v", parsed)
	}
}

func TestSpanIsExportedInTheOTLPShape(t *testing.T) {
	c := newCollector(t)
	tracer := testTracer(t, c)

	_, span := tracer.Start(context.Background(), "POST /api/v1/sessions", KindServer,
		String("http.route", "/api/v1/sessions"), Int("http.status_code", 201), Bool("cached", false))
	span.End()
	flush(t, tracer, c)

	spans := c.spans()
	if len(spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(spans))
	}
	exported := spans[0]
	if exported.Name != "POST /api/v1/sessions" || exported.Kind != int(KindServer) {
		t.Fatalf("span = %+v", exported)
	}
	if len(exported.TraceID) != 32 || len(exported.SpanID) != 16 {
		t.Fatalf("identifiers are not hex of the right width: %+v", exported)
	}
	if exported.ParentSpanID != "" {
		t.Fatalf("a root span reported a parent: %q", exported.ParentSpanID)
	}
	// Timestamps must be strings: a 64-bit nanosecond count does not survive a
	// JSON number in every consumer.
	start, err := strconv.ParseInt(exported.StartTimeUnixNano, 10, 64)
	if err != nil || start == 0 {
		t.Fatalf("start time = %q (%v)", exported.StartTimeUnixNano, err)
	}
	if end, _ := strconv.ParseInt(exported.EndTimeUnixNano, 10, 64); end < start {
		t.Fatalf("end %q precedes start %q", exported.EndTimeUnixNano, exported.StartTimeUnixNano)
	}
	byKey := map[string]otlpAnyValue{}
	for _, attr := range exported.Attributes {
		byKey[attr.Key] = attr.Value
	}
	if value := byKey["http.route"].String; value == nil || *value != "/api/v1/sessions" {
		t.Fatalf("string attribute = %+v", byKey["http.route"])
	}
	// Integers are strings for the same reason timestamps are.
	if value := byKey["http.status_code"].Int; value == nil || *value != "201" {
		t.Fatalf("int attribute = %+v", byKey["http.status_code"])
	}
	if value := byKey["cached"].Bool; value == nil || *value {
		t.Fatalf("bool attribute = %+v", byKey["cached"])
	}
	if exported.Status != nil {
		t.Fatalf("a successful span carried a status: %+v", exported.Status)
	}
}

func TestResourceCarriesTheServiceIdentity(t *testing.T) {
	c := newCollector(t)
	tracer := testTracer(t, c)
	_, span := tracer.Start(context.Background(), "work", KindInternal)
	span.End()
	flush(t, tracer, c)

	byKey := map[string]string{}
	for _, attr := range c.resourceAttributes() {
		if attr.Value.String != nil {
			byKey[attr.Key] = *attr.Value.String
		}
	}
	if byKey["service.name"] != "control-plane" || byKey["service.version"] != "test" {
		t.Fatalf("resource attributes = %+v", byKey)
	}
}

func TestChildSpanInheritsTheTraceAndPointsAtItsParent(t *testing.T) {
	c := newCollector(t)
	tracer := testTracer(t, c)

	ctx, parent := tracer.Start(context.Background(), "parent", KindServer)
	_, child := tracer.Start(ctx, "child", KindClient)
	child.End()
	parent.End()
	flush(t, tracer, c)

	spans := c.spans()
	if len(spans) != 2 {
		t.Fatalf("expected 2 spans, got %d", len(spans))
	}
	byName := map[string]otlpSpan{}
	for _, span := range spans {
		byName[span.Name] = span
	}
	if byName["child"].TraceID != byName["parent"].TraceID {
		t.Fatal("the child started a new trace")
	}
	if byName["child"].ParentSpanID != byName["parent"].SpanID {
		t.Fatalf("child parent = %q, parent span = %q",
			byName["child"].ParentSpanID, byName["parent"].SpanID)
	}
}

// This is the property the whole feature rests on: a span started from an
// extracted header belongs to the caller's trace, not a new one.
func TestExtractedContextContinuesTheCallersTrace(t *testing.T) {
	c := newCollector(t)
	tracer := testTracer(t, c)

	incoming := "00-0102030405060708090a0b0c0d0e0f10-aabbccddeeff0011-01"
	header := http.Header{}
	header.Set(TraceparentHeader, incoming)
	ctx := Extract(context.Background(), header)
	_, span := tracer.Start(ctx, "handler", KindServer)
	span.End()
	flush(t, tracer, c)

	spans := c.spans()
	if len(spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(spans))
	}
	if spans[0].TraceID != "0102030405060708090a0b0c0d0e0f10" {
		t.Fatalf("trace id = %q", spans[0].TraceID)
	}
	if spans[0].ParentSpanID != "aabbccddeeff0011" {
		t.Fatalf("parent span id = %q", spans[0].ParentSpanID)
	}
}

func TestInjectWritesTheActiveSpan(t *testing.T) {
	c := newCollector(t)
	tracer := testTracer(t, c)
	ctx, span := tracer.Start(context.Background(), "outbound", KindClient)
	defer span.End()

	header := http.Header{}
	Inject(ctx, header)
	parsed := ParseTraceparent(header.Get(TraceparentHeader))
	if parsed.TraceID != span.Context().TraceID || parsed.SpanID != span.Context().SpanID {
		t.Fatalf("injected %q for span %+v", header.Get(TraceparentHeader), span.Context())
	}
}

// Injection has to be safe to call on an untraced path, or every call site
// grows a conditional.
func TestInjectOnAnUntracedContextWritesNothing(t *testing.T) {
	header := http.Header{}
	Inject(context.Background(), header)
	if header.Get(TraceparentHeader) != "" {
		t.Fatalf("wrote %q with nothing to propagate", header.Get(TraceparentHeader))
	}
}

func TestErrorsAreReportedAsSpanStatus(t *testing.T) {
	c := newCollector(t)
	tracer := testTracer(t, c)
	_, span := tracer.Start(context.Background(), "failing", KindClient)
	span.RecordError(errors.New("upstream refused"))
	span.End()
	flush(t, tracer, c)

	spans := c.spans()
	if len(spans) != 1 || spans[0].Status == nil {
		t.Fatalf("expected a status, got %+v", spans)
	}
	if spans[0].Status.Code != 2 || spans[0].Status.Message != "upstream refused" {
		t.Fatalf("status = %+v", spans[0].Status)
	}
}

func TestNilErrorDoesNotFailTheSpan(t *testing.T) {
	c := newCollector(t)
	tracer := testTracer(t, c)
	_, span := tracer.Start(context.Background(), "fine", KindClient)
	span.RecordError(nil)
	span.End()
	flush(t, tracer, c)

	if spans := c.spans(); len(spans) != 1 || spans[0].Status != nil {
		t.Fatalf("a nil error produced %+v", spans)
	}
}

// Deferred ends are easy to duplicate on a path that also ends early, and a
// span exported twice would appear twice in the trace.
func TestEndingTwiceExportsOnce(t *testing.T) {
	c := newCollector(t)
	tracer := testTracer(t, c)
	_, span := tracer.Start(context.Background(), "once", KindInternal)
	span.End()
	span.End()
	flush(t, tracer, c)

	if spans := c.spans(); len(spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(spans))
	}
}

// A trace that arrives already sampled must stay sampled whatever this
// process's ratio is, or the trace comes back with holes in it.
func TestSamplingDecisionIsInheritedNotRemade(t *testing.T) {
	c := newCollector(t)
	tracer := New(Config{
		Endpoint: c.server.URL, ServiceName: "worker", SampleRatio: 0.0000001,
	}, slog.New(slog.DiscardHandler))

	header := http.Header{}
	header.Set(TraceparentHeader, "00-0102030405060708090a0b0c0d0e0f10-aabbccddeeff0011-01")
	ctx := Extract(context.Background(), header)
	_, span := tracer.Start(ctx, "continued", KindServer)
	span.End()
	flush(t, tracer, c)

	if spans := c.spans(); len(spans) != 1 {
		t.Fatalf("an inherited sampling decision was overridden: %d spans", len(spans))
	}
}

// The other direction: a parent that was not sampled must not have children
// exported, or the collector receives orphans.
func TestUnsampledParentProducesNoExport(t *testing.T) {
	c := newCollector(t)
	tracer := testTracer(t, c)

	header := http.Header{}
	header.Set(TraceparentHeader, "00-0102030405060708090a0b0c0d0e0f10-aabbccddeeff0011-00")
	ctx := Extract(context.Background(), header)
	_, span := tracer.Start(ctx, "continued", KindServer)
	span.End()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tracer.Shutdown(shutdownCtx)
	if spans := c.spans(); len(spans) != 0 {
		t.Fatalf("an unsampled trace exported %d spans", len(spans))
	}
}

// Tracing is off unless an endpoint is configured, and every method has to
// tolerate that without the callers testing for it.
func TestDisabledTracerIsInert(t *testing.T) {
	var tracer *Tracer
	if configured := New(Config{}, slog.New(slog.DiscardHandler)); configured != nil {
		t.Fatal("an empty endpoint produced a tracer")
	}
	ctx, span := tracer.Start(context.Background(), "nothing", KindServer)
	span.SetAttributes(String("key", "value"))
	span.RecordError(errors.New("ignored"))
	span.Fail("ignored")
	span.End()
	tracer.Shutdown(context.Background())
	if TraceIDFromContext(ctx) != "" {
		t.Fatal("a disabled tracer produced a trace id")
	}
	if Traceparent(ctx) != "" {
		t.Fatal("a disabled tracer produced a traceparent")
	}
}

// A collector that is down must cost log lines, not memory, and must not block
// the request that produced the span.
func TestExportQueueDropsRatherThanBlocks(t *testing.T) {
	unreachable := New(Config{
		Endpoint: "http://127.0.0.1:1", ServiceName: "control-plane", SampleRatio: 1,
	}, slog.New(slog.DiscardHandler))

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range queueSize * 2 {
			_, span := unreachable.Start(context.Background(), "span", KindInternal)
			span.End()
		}
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("producing spans blocked on an unreachable collector")
	}
}

func TestTraceIDFromContextTracksTheActiveSpan(t *testing.T) {
	c := newCollector(t)
	tracer := testTracer(t, c)
	if TraceIDFromContext(context.Background()) != "" {
		t.Fatal("an untraced context reported a trace id")
	}
	ctx, span := tracer.Start(context.Background(), "work", KindInternal)
	defer span.End()
	if TraceIDFromContext(ctx) != span.Context().TraceIDString() {
		t.Fatalf("trace id = %q", TraceIDFromContext(ctx))
	}
}

// Spans are ended from request handlers running in parallel while the exporter
// reads them. Run with -race for this to mean anything.
func TestConcurrentSpansAreSafe(t *testing.T) {
	c := newCollector(t)
	tracer := testTracer(t, c)

	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				ctx, span := tracer.Start(context.Background(), "root", KindServer)
				span.SetAttributes(Int("worker", int64(worker)), Int("iteration", int64(i)))
				_, child := tracer.Start(ctx, "child", KindClient)
				child.RecordError(errors.New("noted"))
				child.End()
				span.End()
			}
		}()
	}
	wg.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tracer.Shutdown(ctx)
}

func TestLogHandlerStampsTheTraceID(t *testing.T) {
	c := newCollector(t)
	tracer := testTracer(t, c)
	var buf strings.Builder
	logger := slog.New(WrapLogHandler(slog.NewJSONHandler(&buf, nil)))

	ctx, span := tracer.Start(context.Background(), "work", KindServer)
	defer span.End()
	logger.InfoContext(ctx, "something happened")
	logger.Info("logged without a context")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(lines))
	}
	var withContext map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &withContext); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if withContext["traceId"] != span.Context().TraceIDString() {
		t.Fatalf("traceId = %v", withContext["traceId"])
	}
	// slog only carries a context on the *Context methods, so the plain call is
	// expected to be uncorrelated rather than to fail.
	if strings.Contains(lines[1], "traceId") {
		t.Fatalf("a context-free line carried a trace id: %s", lines[1])
	}
}

// Attributes attached with With must survive the wrapper, or every logger
// derived from the root loses its fields.
func TestLogHandlerKeepsDerivedAttributes(t *testing.T) {
	var buf strings.Builder
	logger := slog.New(WrapLogHandler(slog.NewJSONHandler(&buf, nil))).With("component", "worker")
	logger.Info("started")
	if !strings.Contains(buf.String(), `"component":"worker"`) {
		t.Fatalf("derived attribute was lost: %s", buf.String())
	}
}
