package broker

import (
	"context"
	"strings"
	"testing"

	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/metrics"
)

func instrumentedMemory() (*Memory, *metrics.Registry) {
	registry := metrics.NewRegistry()
	broker := NewMemory()
	broker.SetMetrics(NewMetrics(registry))
	return broker, registry
}

func scrape(t *testing.T, registry *metrics.Registry) string {
	t.Helper()
	var buf strings.Builder
	registry.Render(&buf)
	return buf.String()
}

func requireMetric(t *testing.T, output string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains(output, line) {
			t.Fatalf("expected %q in:\n%s", line, output)
		}
	}
}

// The gauge is what tells an operator whether consoles are actually attached,
// so it has to come back down when they leave.
func TestSubscriptionGaugeRisesAndFalls(t *testing.T) {
	broker, registry := instrumentedMemory()

	events, err := broker.SubscribeEvents("session-1", make(chan domain.Event, 1))
	if err != nil {
		t.Fatalf("subscribe events: %v", err)
	}
	commands, err := broker.SubscribeCommands("session-1", make(chan domain.SessionCommand, 1))
	if err != nil {
		t.Fatalf("subscribe commands: %v", err)
	}
	requireMetric(t, scrape(t, registry),
		`broker_subscriptions_active{kind="event"} 1`,
		`broker_subscriptions_active{kind="command"} 1`)

	if err := events.Unsubscribe(); err != nil {
		t.Fatalf("unsubscribe events: %v", err)
	}
	if err := commands.Unsubscribe(); err != nil {
		t.Fatalf("unsubscribe commands: %v", err)
	}
	requireMetric(t, scrape(t, registry),
		`broker_subscriptions_active{kind="event"} 0`,
		`broker_subscriptions_active{kind="command"} 0`)
}

// Unsubscribing twice must not push the gauge below zero, which would read as
// a broken exporter rather than a leaked subscription.
func TestRepeatedUnsubscribeCountsOnce(t *testing.T) {
	broker, registry := instrumentedMemory()
	subscription, err := broker.SubscribeEvents("session-1", make(chan domain.Event, 1))
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	_ = subscription.Unsubscribe()
	_ = subscription.Unsubscribe()
	requireMetric(t, scrape(t, registry), `broker_subscriptions_active{kind="event"} 0`)
}

// A full subscriber channel has always been dropped silently. Counting it is
// the point of instrumenting the broker at all: it is the difference between a
// console that is behind and one that has permanently missed an event.
func TestDroppedDeliveriesAreCounted(t *testing.T) {
	broker, registry := instrumentedMemory()
	slow := make(chan domain.Event, 1)
	if _, err := broker.SubscribeEvents("session-1", slow); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	for range 3 {
		if err := broker.PublishEvent(context.Background(),
			domain.Event{SessionID: "session-1", Type: "agent.log"}); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}

	requireMetric(t, scrape(t, registry),
		`broker_deliveries_total{kind="event"} 1`,
		`broker_deliveries_dropped_total{kind="event"} 2`,
		`broker_publishes_total{kind="event",result="ok"} 3`)
}

func TestCommandDropsAreCountedSeparately(t *testing.T) {
	broker, registry := instrumentedMemory()
	slow := make(chan domain.SessionCommand, 1)
	if _, err := broker.SubscribeCommands("session-1", slow); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	for range 2 {
		if err := broker.PublishCommand(context.Background(),
			domain.SessionCommand{SessionID: "session-1"}); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}

	output := scrape(t, registry)
	requireMetric(t, output,
		`broker_deliveries_dropped_total{kind="command"} 1`,
		`broker_publishes_total{kind="command",result="ok"} 2`)
	if strings.Contains(output, `broker_deliveries_dropped_total{kind="event"}`) {
		t.Fatalf("a command drop was counted as an event drop:\n%s", output)
	}
}

// A broker with no metrics attached is the one tests and single-process runs
// use, and it must behave exactly as it did before.
func TestUninstrumentedBrokerStillDelivers(t *testing.T) {
	broker := NewMemory()
	received := make(chan domain.Event, 1)
	if _, err := broker.SubscribeEvents("session-1", received); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if err := broker.PublishEvent(context.Background(),
		domain.Event{SessionID: "session-1", Type: "agent.log"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if len(received) != 1 {
		t.Fatalf("expected the event to be delivered, got %d queued", len(received))
	}
}
