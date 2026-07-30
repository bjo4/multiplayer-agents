package broker

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

const settle = 200 * time.Millisecond

func event(sessionID string, sequence int64) domain.Event {
	return domain.Event{ID: "e-1", SessionID: sessionID, Sequence: sequence, Type: "agent.message.created"}
}

func command(sessionID, id string) domain.SessionCommand {
	return domain.SessionCommand{ID: id, SessionID: sessionID, Type: "instruction"}
}

func receiveEvent(t *testing.T, ch <-chan domain.Event) (domain.Event, bool) {
	t.Helper()
	select {
	case received := <-ch:
		return received, true
	case <-time.After(settle):
		return domain.Event{}, false
	}
}

func expectNoEvent(t *testing.T, ch <-chan domain.Event) {
	t.Helper()
	select {
	case received := <-ch:
		t.Fatalf("unexpected event: %+v", received)
	case <-time.After(settle):
	}
}

func TestMemoryDeliversEventsToEverySubscriberOfThatSession(t *testing.T) {
	broker := NewMemory()
	t.Cleanup(broker.Close)

	first := make(chan domain.Event, 1)
	second := make(chan domain.Event, 1)
	for _, ch := range []chan domain.Event{first, second} {
		subscription, err := broker.SubscribeEvents("s-1", ch)
		if err != nil {
			t.Fatalf("subscribe: %v", err)
		}
		t.Cleanup(func() { _ = subscription.Unsubscribe() })
	}

	if err := broker.PublishEvent(context.Background(), event("s-1", 1)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	// Several browsers watch one Session, so every subscriber must see it.
	for index, ch := range []chan domain.Event{first, second} {
		received, ok := receiveEvent(t, ch)
		if !ok {
			t.Fatalf("subscriber %d received nothing", index)
		}
		if received.Sequence != 1 {
			t.Errorf("subscriber %d got sequence %d", index, received.Sequence)
		}
	}
}

func TestMemoryKeepsSessionsApart(t *testing.T) {
	broker := NewMemory()
	t.Cleanup(broker.Close)

	mine := make(chan domain.Event, 1)
	subscription, err := broker.SubscribeEvents("s-1", mine)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = subscription.Unsubscribe() })

	if err := broker.PublishEvent(context.Background(), event("s-2", 1)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	// A subscriber must never see another Session's timeline.
	expectNoEvent(t, mine)
}

func TestMemoryKeepsEventsAndCommandsApart(t *testing.T) {
	broker := NewMemory()
	t.Cleanup(broker.Close)

	events := make(chan domain.Event, 1)
	commands := make(chan domain.SessionCommand, 1)
	eventSub, err := broker.SubscribeEvents("s-1", events)
	if err != nil {
		t.Fatalf("subscribe events: %v", err)
	}
	t.Cleanup(func() { _ = eventSub.Unsubscribe() })
	commandSub, err := broker.SubscribeCommands("s-1", commands)
	if err != nil {
		t.Fatalf("subscribe commands: %v", err)
	}
	t.Cleanup(func() { _ = commandSub.Unsubscribe() })

	if err := broker.PublishCommand(context.Background(), command("s-1", "c-1")); err != nil {
		t.Fatalf("publish command: %v", err)
	}
	// The Agent's command stream and the browser's event stream share a session
	// id but are different topics.
	expectNoEvent(t, events)
	select {
	case received := <-commands:
		if received.ID != "c-1" {
			t.Errorf("command id = %q", received.ID)
		}
	case <-time.After(settle):
		t.Fatal("the command subscriber received nothing")
	}
}

func TestMemoryStopsDeliveryAfterUnsubscribe(t *testing.T) {
	broker := NewMemory()
	t.Cleanup(broker.Close)

	ch := make(chan domain.Event, 1)
	subscription, err := broker.SubscribeEvents("s-1", ch)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if err := subscription.Unsubscribe(); err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}

	if err := broker.PublishEvent(context.Background(), event("s-1", 1)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	// A closed SSE stream must not keep receiving into a channel nobody reads.
	expectNoEvent(t, ch)
}

func TestMemoryUnsubscribeIsIdempotent(t *testing.T) {
	broker := NewMemory()
	t.Cleanup(broker.Close)

	ch := make(chan domain.Event, 1)
	subscription, err := broker.SubscribeEvents("s-1", ch)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	// Handlers unsubscribe from a defer and may also do so explicitly, so a
	// second call must not panic or remove someone else's subscription.
	for range 3 {
		if err := subscription.Unsubscribe(); err != nil {
			t.Fatalf("unsubscribe: %v", err)
		}
	}
}

func TestMemoryUnsubscribeLeavesOtherSubscribersAlone(t *testing.T) {
	broker := NewMemory()
	t.Cleanup(broker.Close)

	leaving := make(chan domain.Event, 1)
	staying := make(chan domain.Event, 1)
	leavingSub, err := broker.SubscribeEvents("s-1", leaving)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	stayingSub, err := broker.SubscribeEvents("s-1", staying)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = stayingSub.Unsubscribe() })

	if err := leavingSub.Unsubscribe(); err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}
	if err := broker.PublishEvent(context.Background(), event("s-1", 1)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if _, ok := receiveEvent(t, staying); !ok {
		t.Fatal("the remaining subscriber stopped receiving")
	}
	expectNoEvent(t, leaving)
}

// Delivery is deliberately lossy: a publisher must never block on a slow
// subscriber. Durability comes from the event and command tables instead, which
// is why browsers replay by afterSequence and Agents replay unacknowledged
// commands on reconnect. Making this blocking would stall the publisher holding
// the broker lock.
func TestMemoryDropsRatherThanBlockingOnAFullSubscriber(t *testing.T) {
	broker := NewMemory()
	t.Cleanup(broker.Close)

	ch := make(chan domain.Event, 1)
	subscription, err := broker.SubscribeEvents("s-1", ch)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = subscription.Unsubscribe() })

	done := make(chan struct{})
	go func() {
		defer close(done)
		for sequence := range int64(50) {
			_ = broker.PublishEvent(context.Background(), event("s-1", sequence+1))
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publishing blocked on a subscriber that was not reading")
	}

	// The buffered slot holds the first event; the rest were dropped.
	if received, ok := receiveEvent(t, ch); !ok || received.Sequence != 1 {
		t.Fatalf("unexpected buffered event: %+v %v", received, ok)
	}
	expectNoEvent(t, ch)
}

// The control plane subscribes once per SSE stream and per Agent connection, so
// a long-lived process must not accumulate state for Sessions that have ended.
func TestMemoryForgetsSessionsWithNoSubscribers(t *testing.T) {
	broker := NewMemory()
	t.Cleanup(broker.Close)

	for index := range 100 {
		sessionID := "s-" + string(rune('a'+index%26)) + string(rune('a'+index/26))
		events, err := broker.SubscribeEvents(sessionID, make(chan domain.Event, 1))
		if err != nil {
			t.Fatalf("subscribe events: %v", err)
		}
		commands, err := broker.SubscribeCommands(sessionID, make(chan domain.SessionCommand, 1))
		if err != nil {
			t.Fatalf("subscribe commands: %v", err)
		}
		if err := events.Unsubscribe(); err != nil {
			t.Fatalf("unsubscribe events: %v", err)
		}
		if err := commands.Unsubscribe(); err != nil {
			t.Fatalf("unsubscribe commands: %v", err)
		}
	}

	if remaining := topicCount(broker); remaining != 0 {
		t.Fatalf("%d subscription topics survived with no subscribers", remaining)
	}
}

// topicCount reports how much per-session bookkeeping the broker is still
// holding. It reaches into the struct rather than adding production surface
// that exists only for a test.
func topicCount(broker *Memory) int {
	broker.mu.RLock()
	defer broker.mu.RUnlock()
	return len(broker.events) + len(broker.commands)
}

func TestMemoryIsSafeUnderConcurrentUse(t *testing.T) {
	broker := NewMemory()
	t.Cleanup(broker.Close)

	var group sync.WaitGroup
	for worker := range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			sessionID := "s-" + string(rune('a'+worker))
			for round := range 50 {
				ch := make(chan domain.Event, 1)
				subscription, err := broker.SubscribeEvents(sessionID, ch)
				if err != nil {
					t.Errorf("subscribe: %v", err)
					return
				}
				_ = broker.PublishEvent(context.Background(), event(sessionID, int64(round)))
				_ = broker.PublishCommand(context.Background(), command(sessionID, "c"))
				if err := subscription.Unsubscribe(); err != nil {
					t.Errorf("unsubscribe: %v", err)
					return
				}
			}
		}()
	}
	group.Wait()
}

func TestMemoryPublishWithNoSubscribersSucceeds(t *testing.T) {
	broker := NewMemory()
	t.Cleanup(broker.Close)

	// Nothing is watching a queued Session yet, and that is not an error.
	if err := broker.PublishEvent(context.Background(), event("s-1", 1)); err != nil {
		t.Errorf("PublishEvent: %v", err)
	}
	if err := broker.PublishCommand(context.Background(), command("s-1", "c-1")); err != nil {
		t.Errorf("PublishCommand: %v", err)
	}
}
