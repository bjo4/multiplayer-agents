package broker

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/tracing"
)

// spanCollector accepts OTLP/HTTP exports and reports the trace identifiers and
// span names it saw. It reads the payload loosely on purpose: this test is
// about the hop being recorded, not about the wire format, which the tracing
// package tests own.
type spanCollector struct {
	server *httptest.Server

	mu    sync.Mutex
	spans []collectedSpan
}

type collectedSpan struct {
	Name    string `json:"name"`
	TraceID string `json:"traceId"`
}

func newSpanCollector(t *testing.T) *spanCollector {
	t.Helper()
	c := &spanCollector{}
	c.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			ResourceSpans []struct {
				ScopeSpans []struct {
					Spans []collectedSpan `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		}
		_ = json.Unmarshal(body, &payload)
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, resource := range payload.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				c.spans = append(c.spans, scope.Spans...)
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(c.server.Close)
	return c
}

func (c *spanCollector) named(name string) []collectedSpan {
	c.mu.Lock()
	defer c.mu.Unlock()
	var found []collectedSpan
	for _, span := range c.spans {
		if span.Name == name {
			found = append(found, span)
		}
	}
	return found
}

// A flow that crosses Control Plane instances goes through NATS, where there is
// no request to carry a header. Without this the trace stops at the publisher
// and the second instance's work looks unrelated.
func TestEventsCarryTheTraceContextAcrossNATS(t *testing.T) {
	broker := natsBroker(t)
	collector := newSpanCollector(t)
	tracer := tracing.New(tracing.Config{
		Endpoint: collector.server.URL, ServiceName: "control-plane", SampleRatio: 1,
	}, slog.New(slog.DiscardHandler))
	broker.SetTracer(tracer)

	received := make(chan domain.Event, 1)
	subscription, err := broker.SubscribeEvents("session-1", received)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer subscription.Unsubscribe()

	ctx, span := tracer.Start(context.Background(), "publisher", tracing.KindServer)
	traceID := span.Context().TraceIDString()
	if err := broker.PublishEvent(ctx, domain.Event{SessionID: "session-1", Type: "agent.log"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	span.End()

	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("the event was never delivered")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tracer.Shutdown(shutdownCtx)

	hops := collector.named("broker.deliver")
	if len(hops) == 0 {
		t.Fatal("the delivery was not recorded as a hop")
	}
	if hops[0].TraceID != traceID {
		t.Fatalf("the hop started a new trace: %q, published under %q", hops[0].TraceID, traceID)
	}
}

func TestCommandsCarryTheTraceContextAcrossNATS(t *testing.T) {
	broker := natsBroker(t)
	collector := newSpanCollector(t)
	tracer := tracing.New(tracing.Config{
		Endpoint: collector.server.URL, ServiceName: "control-plane", SampleRatio: 1,
	}, slog.New(slog.DiscardHandler))
	broker.SetTracer(tracer)

	received := make(chan domain.SessionCommand, 1)
	subscription, err := broker.SubscribeCommands("session-1", received)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer subscription.Unsubscribe()

	ctx, span := tracer.Start(context.Background(), "publisher", tracing.KindServer)
	traceID := span.Context().TraceIDString()
	if err := broker.PublishCommand(ctx, domain.SessionCommand{SessionID: "session-1"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	span.End()

	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("the command was never delivered")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tracer.Shutdown(shutdownCtx)

	hops := collector.named("broker.deliver")
	if len(hops) == 0 || hops[0].TraceID != traceID {
		t.Fatalf("command hop = %+v, published under %q", hops, traceID)
	}
}

// Publishing from an untraced context must still deliver: tracing is off by
// default and the broker is on the critical path for every Session.
func TestPublishWithoutATraceStillDelivers(t *testing.T) {
	broker := natsBroker(t)
	received := make(chan domain.Event, 1)
	subscription, err := broker.SubscribeEvents("session-1", received)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer subscription.Unsubscribe()

	if err := broker.PublishEvent(context.Background(),
		domain.Event{SessionID: "session-1", Type: "agent.log"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("an untraced event was never delivered")
	}
}
