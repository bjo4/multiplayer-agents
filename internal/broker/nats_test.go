package broker

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

// These need a real NATS server and are skipped without one, so the default
// `go test ./...` stays hermetic.
//
//	docker run --rm -d -p 4222:4222 nats:2.11-alpine
//	NATS_URL=nats://localhost:4222 go test ./internal/broker
func natsBroker(t *testing.T) *NATS {
	t.Helper()
	url := os.Getenv("NATS_URL")
	if url == "" {
		t.Skip("set NATS_URL to run the NATS broker tests")
	}
	broker, err := NewNATS(url)
	if err != nil {
		t.Fatalf("NewNATS: %v", err)
	}
	t.Cleanup(broker.Close)
	return broker
}

func TestNATSRoundTripsAnEvent(t *testing.T) {
	broker := natsBroker(t)
	ch := make(chan domain.Event, 4)
	subscription, err := broker.SubscribeEvents("s-1", ch)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = subscription.Unsubscribe() })

	sent := event("s-1", 7)
	sent.Payload = []byte(`{"message":"hello"}`)
	if err := broker.PublishEvent(context.Background(), sent); err != nil {
		t.Fatalf("publish: %v", err)
	}

	received, ok := receiveEvent(t, ch)
	if !ok {
		t.Fatal("the event never arrived")
	}
	// The event crosses the wire as JSON, so the fields the console reads have
	// to survive the round trip.
	if received.SessionID != "s-1" || received.Sequence != 7 || received.Type != sent.Type {
		t.Fatalf("unexpected event: %+v", received)
	}
	if string(received.Payload) != `{"message":"hello"}` {
		t.Errorf("payload = %s", received.Payload)
	}
}

// This is the property high availability rests on: a browser subscribed on one
// Control Plane instance must see events published by another.
func TestNATSDeliversAcrossSeparateConnections(t *testing.T) {
	subscriber := natsBroker(t)
	publisher := natsBroker(t)

	ch := make(chan domain.Event, 4)
	subscription, err := subscriber.SubscribeEvents("s-1", ch)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = subscription.Unsubscribe() })
	// The subscription has to be established server-side before publishing;
	// NATS core does not retain messages for a subject with no listener.
	if err := subscriber.conn.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	if err := publisher.PublishEvent(context.Background(), event("s-1", 3)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	received, ok := receiveEvent(t, ch)
	if !ok {
		t.Fatal("an event published on one connection never reached the other")
	}
	if received.Sequence != 3 {
		t.Errorf("sequence = %d", received.Sequence)
	}
}

// The other half of the same property: a human command issued on one instance
// must reach the Agent WebSocket held by another.
func TestNATSDeliversCommandsAcrossSeparateConnections(t *testing.T) {
	subscriber := natsBroker(t)
	publisher := natsBroker(t)

	ch := make(chan domain.SessionCommand, 4)
	subscription, err := subscriber.SubscribeCommands("s-1", ch)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = subscription.Unsubscribe() })
	if err := subscriber.conn.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	sent := command("s-1", "c-1")
	sent.Payload = []byte(`{"content":"steer left"}`)
	if err := publisher.PublishCommand(context.Background(), sent); err != nil {
		t.Fatalf("publish: %v", err)
	}
	select {
	case received := <-ch:
		if received.ID != "c-1" || received.Type != "instruction" {
			t.Fatalf("unexpected command: %+v", received)
		}
		if string(received.Payload) != `{"content":"steer left"}` {
			t.Errorf("payload = %s", received.Payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a command published on one connection never reached the other")
	}
}

func TestNATSKeepsSessionsApart(t *testing.T) {
	broker := natsBroker(t)
	mine := make(chan domain.Event, 4)
	subscription, err := broker.SubscribeEvents("s-1", mine)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = subscription.Unsubscribe() })
	if err := broker.conn.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	if err := broker.PublishEvent(context.Background(), event("s-2", 1)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	// Subjects are per Session, so another Session's timeline must not arrive.
	expectNoEvent(t, mine)
}

func TestNATSKeepsEventsAndCommandsApart(t *testing.T) {
	broker := natsBroker(t)
	events := make(chan domain.Event, 4)
	eventSub, err := broker.SubscribeEvents("s-1", events)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = eventSub.Unsubscribe() })
	if err := broker.conn.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	if err := broker.PublishCommand(context.Background(), command("s-1", "c-1")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	expectNoEvent(t, events)
}

func TestNATSStopsDeliveryAfterUnsubscribe(t *testing.T) {
	broker := natsBroker(t)
	ch := make(chan domain.Event, 4)
	subscription, err := broker.SubscribeEvents("s-1", ch)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if err := subscription.Unsubscribe(); err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}
	if err := broker.conn.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	if err := broker.PublishEvent(context.Background(), event("s-1", 1)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	expectNoEvent(t, ch)
}

// Publishing with nobody listening is normal: a Session can be queued before
// any browser opens its timeline.
func TestNATSPublishWithNoSubscribersSucceeds(t *testing.T) {
	broker := natsBroker(t)
	if err := broker.PublishEvent(context.Background(), event("s-nobody", 1)); err != nil {
		t.Errorf("PublishEvent: %v", err)
	}
	if err := broker.PublishCommand(context.Background(), command("s-nobody", "c-1")); err != nil {
		t.Errorf("PublishCommand: %v", err)
	}
}

// NATS core is at-most-once and this subscription drops rather than blocks, so
// a slow subscriber loses messages instead of stalling the publisher. That is
// why events and commands are also persisted and replayed.
func TestNATSDropsRatherThanBlockingOnAFullSubscriber(t *testing.T) {
	broker := natsBroker(t)
	ch := make(chan domain.Event, 1)
	subscription, err := broker.SubscribeEvents("s-1", ch)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = subscription.Unsubscribe() })
	if err := broker.conn.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for sequence := range int64(200) {
			_ = broker.PublishEvent(context.Background(), event("s-1", sequence+1))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("publishing blocked on a subscriber that was not reading")
	}
	if _, ok := receiveEvent(t, ch); !ok {
		t.Fatal("the buffered slot was empty")
	}
}

func TestNewNATSRejectsAnUnreachableServer(t *testing.T) {
	// A misconfigured NATS_URL must fail at start-up, not at the first publish.
	if _, err := NewNATS("nats://127.0.0.1:1"); err == nil {
		t.Fatal("an unreachable server was accepted")
	}
}
