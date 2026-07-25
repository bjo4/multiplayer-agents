package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

func TestEventAppendIsIdempotent(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	now := time.Now().UTC()
	session := domain.Session{
		ID: "session", OrganizationID: "org", WorkspaceID: "workspace",
		AgentVersionID: "agent", CreatedBy: "user", ControllerUserID: "user",
		State: domain.SessionQueued, Version: 1, Input: json.RawMessage(`{}`),
		CreatedAt: now, UpdatedAt: now,
	}
	created := domain.Event{
		ID: "created", SessionID: session.ID, SchemaVersion: "1.0",
		Type: "session.created", OccurredAt: now, Payload: json.RawMessage(`{}`),
	}
	if err := memory.CreateSession(ctx, session, created); err != nil {
		t.Fatal(err)
	}
	event := domain.Event{
		ID: "event-1", SessionID: session.ID, SchemaVersion: "1.0",
		Type: "agent.status.changed", ClientEventID: "client-1",
		OccurredAt: now, Payload: json.RawMessage(`{"message":"working"}`),
	}
	first, err := memory.AppendEvent(ctx, event)
	if err != nil {
		t.Fatal(err)
	}
	event.ID = "event-2"
	second, err := memory.AppendEvent(ctx, event)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || first.Sequence != 2 {
		t.Fatalf("duplicate event was not deduplicated: %#v %#v", first, second)
	}
}

func TestSessionModelSelectionCanChangeWithoutMutatingSession(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	now := time.Now().UTC()
	session := domain.Session{
		ID: "session-model", OrganizationID: "org", WorkspaceID: "workspace",
		AgentVersionID: "agent", CreatedBy: "user", ControllerUserID: "user",
		State: domain.SessionRunning, Version: 2, Input: json.RawMessage(`{}`),
		CreatedAt: now, UpdatedAt: now,
	}
	event := domain.Event{
		ID: "created-model", SessionID: session.ID, SchemaVersion: "1.0",
		Type: "session.created", OccurredAt: now, Payload: json.RawMessage(`{}`),
	}
	if err := memory.CreateSession(ctx, session, event); err != nil {
		t.Fatal(err)
	}
	selection := domain.SessionModelSelection{
		SessionID: session.ID, BindingName: "primary", ProviderID: "provider-a",
		Model: "model-a", UpdatedBy: "user", UpdatedAt: now,
	}
	if err := memory.SetSessionModel(ctx, selection); err != nil {
		t.Fatal(err)
	}
	selection.ProviderID, selection.Model = "provider-b", "model-b"
	if err := memory.SetSessionModel(ctx, selection); err != nil {
		t.Fatal(err)
	}
	got, err := memory.SessionModel(ctx, session.ID, "primary")
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderID != "provider-b" || got.Model != "model-b" {
		t.Fatalf("unexpected selection: %#v", got)
	}
	unchanged, err := memory.Session(ctx, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.Version != 2 {
		t.Fatalf("model switch mutated session concurrency version: %d", unchanged.Version)
	}
}

func TestExpiredRuntimeLeaseCanBeRecoveredAndRequeued(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	now := time.Now().UTC()
	agent := domain.AgentVersion{ID: "agent-recovery"}
	if err := memory.CreateAgentVersion(ctx, agent); err != nil {
		t.Fatal(err)
	}
	expired := now.Add(-time.Minute)
	session := domain.Session{
		ID: "session-recovery", AgentVersionID: agent.ID,
		State: domain.SessionRunning, Version: 3,
		WorkerID: "worker-old", RunnerID: "runner-a", LeaseExpiresAt: &expired,
		CreatedAt: now, UpdatedAt: now,
	}
	created := domain.Event{
		ID: "created-recovery", SessionID: session.ID, SchemaVersion: "1.0",
		Type: "session.created", OccurredAt: now, Payload: json.RawMessage(`{}`),
	}
	if err := memory.CreateSession(ctx, session, created); err != nil {
		t.Fatal(err)
	}
	leaseUntil := now.Add(time.Minute)
	job, err := memory.RecoverRuntimeJob(ctx, "worker-new", "runner-a", leaseUntil)
	if err != nil {
		t.Fatal(err)
	}
	if !job.Recovered || job.Session.WorkerID != "worker-new" || job.Session.Version != 4 {
		t.Fatalf("unexpected recovery job: %#v", job)
	}
	requeued, err := memory.RequeueRuntimeSession(ctx, session.ID, "worker-new")
	if err != nil {
		t.Fatal(err)
	}
	if requeued.State != domain.SessionQueued || requeued.WorkerID != "" ||
		requeued.RunnerID != "" || requeued.LeaseExpiresAt != nil {
		t.Fatalf("unexpected requeued session: %#v", requeued)
	}
}

func TestSessionCommandRemainsPendingUntilAcknowledged(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	now := time.Now().UTC()
	session := domain.Session{ID: "session-command", State: domain.SessionRunning}
	created := domain.Event{
		ID: "created-command", SessionID: session.ID, SchemaVersion: "1.0",
		Type: "session.created", OccurredAt: now, Payload: json.RawMessage(`{}`),
	}
	if err := memory.CreateSession(ctx, session, created); err != nil {
		t.Fatal(err)
	}
	command := domain.SessionCommand{
		ID: "command-1", SessionID: session.ID, Type: "instruction",
		Payload: json.RawMessage(`{"content":"continue"}`), CreatedAt: now,
	}
	if err := memory.CreateSessionCommand(ctx, command); err != nil {
		t.Fatal(err)
	}
	pending, err := memory.PendingSessionCommands(ctx, session.ID, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending commands = %#v, %v", pending, err)
	}
	if err := memory.AcknowledgeSessionCommand(ctx, session.ID, command.ID); err != nil {
		t.Fatal(err)
	}
	pending, err = memory.PendingSessionCommands(ctx, session.ID, 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("acknowledged command remained pending: %#v, %v", pending, err)
	}
}
