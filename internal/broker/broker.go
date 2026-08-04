package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/tracing"
	"github.com/nats-io/nats.go"
)

type Subscription interface {
	Unsubscribe() error
}

type Broker interface {
	Close()
	PublishEvent(context.Context, domain.Event) error
	SubscribeEvents(string, chan<- domain.Event) (Subscription, error)
	PublishCommand(context.Context, domain.SessionCommand) error
	SubscribeCommands(string, chan<- domain.SessionCommand) (Subscription, error)
}

type memorySubscription struct {
	once sync.Once
	fn   func()
}

func (s *memorySubscription) Unsubscribe() error {
	s.once.Do(s.fn)
	return nil
}

type Memory struct {
	mu       sync.RWMutex
	nextID   int
	events   map[string]map[int]chan<- domain.Event
	commands map[string]map[int]chan<- domain.SessionCommand
	metrics  *Metrics
}

// SetMetrics attaches instrumentation. It is called once at construction,
// before any publisher or subscriber exists, so it does not take the lock.
func (m *Memory) SetMetrics(recorder *Metrics) { m.metrics = recorder }

func NewMemory() *Memory {
	return &Memory{
		events:   map[string]map[int]chan<- domain.Event{},
		commands: map[string]map[int]chan<- domain.SessionCommand{},
	}
}

func (m *Memory) Close() {}

func (m *Memory) PublishEvent(_ context.Context, event domain.Event) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, target := range m.events[event.SessionID] {
		select {
		case target <- event:
			m.metrics.delivered(kindEvent, true)
		default:
			// A full channel means a console fell behind and will miss this
			// event. It has always been dropped silently; now it is counted.
			m.metrics.delivered(kindEvent, false)
		}
	}
	m.metrics.published(kindEvent, nil)
	return nil
}

func (m *Memory) SubscribeEvents(sessionID string, ch chan<- domain.Event) (Subscription, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	id := m.nextID
	if m.events[sessionID] == nil {
		m.events[sessionID] = map[int]chan<- domain.Event{}
	}
	m.events[sessionID][id] = ch
	m.metrics.subscribed(kindEvent)
	return &memorySubscription{fn: func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.metrics.unsubscribed(kindEvent)
		delete(m.events[sessionID], id)
		// Drop the session's bucket once it is empty. Leaving it behind would
		// grow the map by one entry per Session for the process's lifetime.
		if len(m.events[sessionID]) == 0 {
			delete(m.events, sessionID)
		}
	}}, nil
}

func (m *Memory) PublishCommand(_ context.Context, command domain.SessionCommand) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, target := range m.commands[command.SessionID] {
		select {
		case target <- command:
			m.metrics.delivered(kindCommand, true)
		default:
			m.metrics.delivered(kindCommand, false)
		}
	}
	m.metrics.published(kindCommand, nil)
	return nil
}

func (m *Memory) SubscribeCommands(sessionID string, ch chan<- domain.SessionCommand) (Subscription, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	id := m.nextID
	if m.commands[sessionID] == nil {
		m.commands[sessionID] = map[int]chan<- domain.SessionCommand{}
	}
	m.commands[sessionID][id] = ch
	m.metrics.subscribed(kindCommand)
	return &memorySubscription{fn: func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.metrics.unsubscribed(kindCommand)
		delete(m.commands[sessionID], id)
		if len(m.commands[sessionID]) == 0 {
			delete(m.commands, sessionID)
		}
	}}, nil
}

type NATS struct {
	conn    *nats.Conn
	metrics *Metrics
	tracer  *tracing.Tracer
}

// SetTracer attaches tracing. Like SetMetrics it is called once at construction.
func (b *NATS) SetTracer(tracer *tracing.Tracer) { b.tracer = tracer }

// SetMetrics attaches instrumentation. As with Memory, it is called once at
// construction, before the first publish or subscription.
func (b *NATS) SetMetrics(recorder *Metrics) { b.metrics = recorder }

// instrumentedSubscription keeps the active-subscription gauge honest when the
// caller unsubscribes, without the broker having to track subscriptions itself.
type instrumentedSubscription struct {
	Subscription
	once sync.Once
	done func()
}

func (s *instrumentedSubscription) Unsubscribe() error {
	s.once.Do(s.done)
	return s.Subscription.Unsubscribe()
}

func NewNATS(url string) (*NATS, error) {
	conn, err := nats.Connect(url, nats.Name("multiplayer-agent-control-plane"))
	if err != nil {
		return nil, fmt.Errorf("connect nats: %w", err)
	}
	return &NATS{conn: conn}, nil
}

func (b *NATS) Close() { b.conn.Close() }

// tracedMessage carries the publisher's trace context in a NATS header rather than in
// the payload, so a subscriber on another instance can join the trace without
// the event and command contracts growing a field a tenant would then see.
func tracedMessage(ctx context.Context, subject string, data []byte) *nats.Msg {
	msg := &nats.Msg{Subject: subject, Data: data}
	if traceparent := tracing.Traceparent(ctx); traceparent != "" {
		msg.Header = nats.Header{tracing.TraceparentHeader: []string{traceparent}}
	}
	return msg
}

// recordHop notes that a message crossed into this instance. The subscriber
// side hands messages to a channel rather than a call stack, so there is no
// span to nest under; a hop of its own is what makes the jump visible in the
// trace, which on a multi-instance deployment is the thing worth seeing.
func (b *NATS) recordHop(msg *nats.Msg, kind string) {
	if b.tracer == nil || msg.Header == nil {
		return
	}
	parent := tracing.ParseTraceparent(msg.Header.Get(tracing.TraceparentHeader))
	if !parent.Valid() {
		return
	}
	ctx := tracing.ContextWithRemoteSpanContext(context.Background(), parent)
	_, span := b.tracer.Start(ctx, "broker.deliver", tracing.KindConsumer,
		tracing.String("messaging.destination.name", msg.Subject),
		tracing.String("messaging.operation.name", kind))
	span.End()
}

func eventSubject(sessionID string) string   { return "session." + sessionID + ".events" }
func commandSubject(sessionID string) string { return "session." + sessionID + ".commands" }

func (b *NATS) PublishEvent(ctx context.Context, event domain.Event) error {
	data, err := json.Marshal(event)
	if err != nil {
		b.metrics.published(kindEvent, err)
		return err
	}
	err = b.conn.PublishMsg(tracedMessage(ctx, eventSubject(event.SessionID), data))
	b.metrics.published(kindEvent, err)
	return err
}

func (b *NATS) SubscribeEvents(sessionID string, ch chan<- domain.Event) (Subscription, error) {
	subscription, err := b.conn.Subscribe(eventSubject(sessionID), func(message *nats.Msg) {
		b.recordHop(message, kindEvent)
		var event domain.Event
		if json.Unmarshal(message.Data, &event) != nil {
			b.metrics.decodeFailed(kindEvent)
			return
		}
		select {
		case ch <- event:
			b.metrics.delivered(kindEvent, true)
		default:
			b.metrics.delivered(kindEvent, false)
		}
	})
	if err != nil {
		return nil, err
	}
	return b.instrument(subscription, kindEvent), nil
}

func (b *NATS) PublishCommand(ctx context.Context, command domain.SessionCommand) error {
	data, err := json.Marshal(command)
	if err != nil {
		b.metrics.published(kindCommand, err)
		return err
	}
	err = b.conn.PublishMsg(tracedMessage(ctx, commandSubject(command.SessionID), data))
	b.metrics.published(kindCommand, err)
	return err
}

func (b *NATS) SubscribeCommands(sessionID string, ch chan<- domain.SessionCommand) (Subscription, error) {
	subscription, err := b.conn.Subscribe(commandSubject(sessionID), func(message *nats.Msg) {
		b.recordHop(message, kindCommand)
		var command domain.SessionCommand
		if json.Unmarshal(message.Data, &command) != nil {
			b.metrics.decodeFailed(kindCommand)
			return
		}
		select {
		case ch <- command:
			b.metrics.delivered(kindCommand, true)
		default:
			b.metrics.delivered(kindCommand, false)
		}
	})
	if err != nil {
		return nil, err
	}
	return b.instrument(subscription, kindCommand), nil
}

// instrument counts the subscription and arranges for it to be discounted on
// unsubscribe. Without metrics attached the subscription is returned untouched.
func (b *NATS) instrument(subscription Subscription, kind string) Subscription {
	if b.metrics == nil {
		return subscription
	}
	b.metrics.subscribed(kind)
	return &instrumentedSubscription{
		Subscription: subscription,
		done:         func() { b.metrics.unsubscribed(kind) },
	}
}
