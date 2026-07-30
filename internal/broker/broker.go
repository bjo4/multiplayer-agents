package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/bjo4/multiplayer-agents/internal/domain"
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
}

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
		default:
		}
	}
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
	return &memorySubscription{fn: func() {
		m.mu.Lock()
		defer m.mu.Unlock()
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
		default:
		}
	}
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
	return &memorySubscription{fn: func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.commands[sessionID], id)
		if len(m.commands[sessionID]) == 0 {
			delete(m.commands, sessionID)
		}
	}}, nil
}

type NATS struct {
	conn *nats.Conn
}

func NewNATS(url string) (*NATS, error) {
	conn, err := nats.Connect(url, nats.Name("multiplayer-agent-control-plane"))
	if err != nil {
		return nil, fmt.Errorf("connect nats: %w", err)
	}
	return &NATS{conn: conn}, nil
}

func (b *NATS) Close() { b.conn.Close() }

func eventSubject(sessionID string) string   { return "session." + sessionID + ".events" }
func commandSubject(sessionID string) string { return "session." + sessionID + ".commands" }

func (b *NATS) PublishEvent(_ context.Context, event domain.Event) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return b.conn.Publish(eventSubject(event.SessionID), data)
}

func (b *NATS) SubscribeEvents(sessionID string, ch chan<- domain.Event) (Subscription, error) {
	return b.conn.Subscribe(eventSubject(sessionID), func(message *nats.Msg) {
		var event domain.Event
		if json.Unmarshal(message.Data, &event) == nil {
			select {
			case ch <- event:
			default:
			}
		}
	})
}

func (b *NATS) PublishCommand(_ context.Context, command domain.SessionCommand) error {
	data, err := json.Marshal(command)
	if err != nil {
		return err
	}
	return b.conn.Publish(commandSubject(command.SessionID), data)
}

func (b *NATS) SubscribeCommands(sessionID string, ch chan<- domain.SessionCommand) (Subscription, error) {
	return b.conn.Subscribe(commandSubject(sessionID), func(message *nats.Msg) {
		var command domain.SessionCommand
		if json.Unmarshal(message.Data, &command) == nil {
			select {
			case ch <- command:
			default:
			}
		}
	})
}
