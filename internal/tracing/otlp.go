package tracing

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// queueSize bounds what an unreachable collector can cost. Spans past it are
	// dropped rather than allowed to grow the heap; instrumentation must never
	// be the reason a process dies.
	queueSize = 2048
	// batchSize and batchWait trade export requests against how long a finished
	// span waits to become visible.
	batchSize     = 256
	batchWait     = 5 * time.Second
	exportTimeout = 10 * time.Second
)

type exporter struct {
	config Config
	log    *slog.Logger
	client *http.Client
	url    string

	queue chan *Span
	done  chan struct{}
	// stopped guards against a second Shutdown closing an already closed channel.
	stopped sync.Once

	mu      sync.Mutex
	dropped int
}

func newExporter(config Config, log *slog.Logger) *exporter {
	e := &exporter{
		config: config, log: log,
		client: &http.Client{Timeout: exportTimeout},
		url:    strings.TrimRight(config.Endpoint, "/") + "/v1/traces",
		queue:  make(chan *Span, queueSize),
		done:   make(chan struct{}),
	}
	go e.run()
	return e
}

// enqueue never blocks. A slow or unreachable collector must not become
// back-pressure on the request that produced the span.
func (e *exporter) enqueue(span *Span) {
	select {
	case e.queue <- span:
	default:
		e.mu.Lock()
		e.dropped++
		count := e.dropped
		e.mu.Unlock()
		// Logged sparsely: a collector that is down would otherwise produce one
		// line per span, which is the same failure in a different pipe.
		if count == 1 || count%1000 == 0 {
			e.log.Warn("dropping spans; the trace collector is not keeping up",
				"dropped", count)
		}
	}
}

func (e *exporter) run() {
	ticker := time.NewTicker(batchWait)
	defer ticker.Stop()
	batch := make([]*Span, 0, batchSize)
	for {
		select {
		case span, ok := <-e.queue:
			if !ok {
				e.send(batch)
				close(e.done)
				return
			}
			batch = append(batch, span)
			if len(batch) >= batchSize {
				e.send(batch)
				batch = batch[:0]
			}
		case <-ticker.C:
			if len(batch) > 0 {
				e.send(batch)
				batch = batch[:0]
			}
		}
	}
}

func (e *exporter) shutdown(ctx context.Context) {
	e.stopped.Do(func() { close(e.queue) })
	select {
	case <-e.done:
	case <-ctx.Done():
		e.log.Warn("gave up flushing spans at shutdown")
	}
}

func (e *exporter) send(batch []*Span) {
	if len(batch) == 0 {
		return
	}
	payload, err := json.Marshal(e.encode(batch))
	if err != nil {
		e.log.Warn("encode spans", "error", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), exportTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url, bytes.NewReader(payload))
	if err != nil {
		e.log.Warn("build span export request", "error", err)
		return
	}
	request.Header.Set("Content-Type", "application/json")
	for key, value := range e.config.Headers {
		request.Header.Set(key, value)
	}
	response, err := e.client.Do(request)
	if err != nil {
		// Not retried: a batch is already stale by the time an export fails, and
		// a retry queue would compete with the spans still being produced.
		e.log.Warn("export spans", "error", err, "spans", len(batch))
		return
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		e.log.Warn("trace collector rejected the export",
			"status", response.StatusCode, "spans", len(batch))
	}
}

// The OTLP/HTTP JSON encoding. Identifiers are hex strings and timestamps are
// decimal strings, because the protobuf mapping makes both 64-bit values that
// JSON numbers cannot carry exactly.
type otlpPayload struct {
	ResourceSpans []otlpResourceSpans `json:"resourceSpans"`
}

type otlpResourceSpans struct {
	Resource   otlpResource    `json:"resource"`
	ScopeSpans []otlpScopeSpan `json:"scopeSpans"`
}

type otlpResource struct {
	Attributes []otlpAttribute `json:"attributes"`
}

type otlpScopeSpan struct {
	Scope otlpScope  `json:"scope"`
	Spans []otlpSpan `json:"spans"`
}

type otlpScope struct {
	Name string `json:"name"`
}

type otlpSpan struct {
	TraceID           string          `json:"traceId"`
	SpanID            string          `json:"spanId"`
	ParentSpanID      string          `json:"parentSpanId,omitempty"`
	Name              string          `json:"name"`
	Kind              int             `json:"kind"`
	StartTimeUnixNano string          `json:"startTimeUnixNano"`
	EndTimeUnixNano   string          `json:"endTimeUnixNano"`
	Attributes        []otlpAttribute `json:"attributes,omitempty"`
	Status            *otlpStatus     `json:"status,omitempty"`
}

type otlpStatus struct {
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
}

type otlpAttribute struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpAnyValue struct {
	String *string `json:"stringValue,omitempty"`
	Int    *string `json:"intValue,omitempty"`
	Bool   *bool   `json:"boolValue,omitempty"`
}

func (e *exporter) encode(batch []*Span) otlpPayload {
	spans := make([]otlpSpan, 0, len(batch))
	for _, span := range batch {
		spans = append(spans, span.encode())
	}
	resource := otlpResource{Attributes: []otlpAttribute{
		attribute(String("service.name", e.config.ServiceName)),
	}}
	if e.config.ServiceVersion != "" {
		resource.Attributes = append(resource.Attributes,
			attribute(String("service.version", e.config.ServiceVersion)))
	}
	return otlpPayload{ResourceSpans: []otlpResourceSpans{{
		Resource: resource,
		ScopeSpans: []otlpScopeSpan{{
			Scope: otlpScope{Name: "agent-platform"},
			Spans: spans,
		}},
	}}}
}

func (s *Span) encode() otlpSpan {
	s.mu.Lock()
	defer s.mu.Unlock()
	encoded := otlpSpan{
		TraceID:           s.context.TraceIDString(),
		SpanID:            s.context.SpanIDString(),
		Name:              s.name,
		Kind:              int(s.kind),
		StartTimeUnixNano: strconv.FormatInt(s.start.UnixNano(), 10),
		EndTimeUnixNano:   strconv.FormatInt(s.end.UnixNano(), 10),
	}
	if s.parent != [8]byte{} {
		encoded.ParentSpanID = hex.EncodeToString(s.parent[:])
	}
	for _, attr := range s.attributes {
		encoded.Attributes = append(encoded.Attributes, attribute(attr))
	}
	if s.failed {
		// 2 is STATUS_CODE_ERROR. Unset is left absent rather than sent as 0,
		// which reads the same to a collector and is less to transmit.
		encoded.Status = &otlpStatus{Code: 2, Message: s.errMessage}
	}
	return encoded
}

func attribute(attr Attr) otlpAttribute {
	encoded := otlpAttribute{Key: attr.Key}
	switch attr.kind {
	case attrInt:
		value := strconv.FormatInt(attr.Int, 10)
		encoded.Value.Int = &value
	case attrBool:
		value := attr.Bool
		encoded.Value.Bool = &value
	default:
		value := attr.String
		encoded.Value.String = &value
	}
	return encoded
}
