package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

const testTraceparent = "00-0102030405060708090a0b0c0d0e0f10-aabbccddeeff0011-01"

func queuedSession(t *testing.T, memory *Memory, traceContext string) domain.Session {
	t.Helper()
	now := time.Now().UTC()
	session := domain.Session{
		ID: "session", OrganizationID: "org", WorkspaceID: "workspace",
		AgentVersionID: "agent", CreatedBy: "user", ControllerUserID: "user",
		State: domain.SessionQueued, Version: 1, Input: json.RawMessage(`{}`),
		CreatedAt: now, UpdatedAt: now, TraceContext: traceContext,
	}
	created := domain.Event{
		ID: "created", SessionID: session.ID, SchemaVersion: "1.0",
		Type: "session.created", OccurredAt: now, Payload: json.RawMessage(`{}`),
	}
	if err := memory.CreateSession(context.Background(), session, created); err != nil {
		t.Fatalf("create session: %v", err)
	}
	return session
}

// A Worker is not addressable: it polls, so there is no request in flight to
// carry a header when work changes hands. The trace has to survive in the row.
func TestClaimedJobCarriesTheCreatingTraceContext(t *testing.T) {
	memory := NewMemory()
	queuedSession(t, memory, testTraceparent)

	job, err := memory.ClaimRuntimeJob(context.Background(), "worker-a", "runner-a",
		time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if job.TraceContext != testTraceparent {
		t.Fatalf("job trace context = %q", job.TraceContext)
	}
}

// Tracing is off by default, and a Session created then must still be claimable.
func TestClaimedJobWithoutATraceIsUnaffected(t *testing.T) {
	memory := NewMemory()
	queuedSession(t, memory, "")

	job, err := memory.ClaimRuntimeJob(context.Background(), "worker-a", "runner-a",
		time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if job.TraceContext != "" {
		t.Fatalf("expected no trace context, got %q", job.TraceContext)
	}
	if job.Session.ID == "" {
		t.Fatal("the job did not carry its Session")
	}
}

// Recovery after a Worker restart is the case where a trace is most useful, so
// the adopted job has to carry the context too.
func TestRecoveredJobCarriesTheTraceContext(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	queuedSession(t, memory, testTraceparent)

	claimed, err := memory.ClaimRuntimeJob(ctx, "worker-a", "runner-a", time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := memory.TransitionSession(ctx, claimed.Session.ID, claimed.Session.Version,
		domain.SessionRunning, "worker-a"); err != nil {
		t.Fatalf("transition: %v", err)
	}

	recovered, err := memory.RecoverRuntimeJob(ctx, "worker-b", "runner-a", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if recovered.TraceContext != testTraceparent {
		t.Fatalf("recovered job trace context = %q", recovered.TraceContext)
	}
}

// The Session type crosses the public API. Its trace context is an internal
// detail of the queue and must not appear in what a tenant reads back.
func TestSessionJSONDoesNotCarryTheTraceContext(t *testing.T) {
	encoded, err := json.Marshal(domain.Session{ID: "session", TraceContext: testTraceparent})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(encoded), testTraceparent) {
		t.Fatalf("the trace context leaked into the Session contract: %s", encoded)
	}
	if strings.Contains(string(encoded), "traceContext") {
		t.Fatalf("the Session contract grew a traceContext field: %s", encoded)
	}
}
