package store

import (
	"context"
	"testing"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

func queued(id, workerID string) domain.MCPToolCall {
	return domain.MCPToolCall{
		ID: id, OrganizationID: "org-1", SessionID: "session-" + id,
		WorkerID: workerID, Request: []byte("sealed-" + id),
	}
}

func TestClaimMCPToolCallOnlyReleasesWorkToTheOwningWorker(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	if err := memory.SubmitMCPToolCall(ctx, queued("call-1", "worker-a")); err != nil {
		t.Fatalf("submit: %v", err)
	}

	if _, err := memory.ClaimMCPToolCall(ctx, "worker-b"); err == nil {
		t.Fatal("a worker claimed a call for a Session it does not own")
	}
	claimed, err := memory.ClaimMCPToolCall(ctx, "worker-a")
	if err != nil || claimed.ID != "call-1" {
		t.Fatalf("owning worker did not claim its call: %+v %v", claimed, err)
	}
	if string(claimed.Request) != "sealed-call-1" {
		t.Fatalf("the sealed request was not returned: %s", claimed.Request)
	}
	// Claiming is exclusive; a second claim must not hand out the same work.
	if _, err := memory.ClaimMCPToolCall(ctx, "worker-a"); err == nil {
		t.Fatal("the same call was claimed twice")
	}
}

func TestClaimMCPToolCallIsFirstInFirstOutPerWorker(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	for _, call := range []domain.MCPToolCall{
		queued("call-1", "worker-a"),
		queued("call-2", "worker-b"),
		queued("call-3", "worker-a"),
	} {
		if err := memory.SubmitMCPToolCall(ctx, call); err != nil {
			t.Fatalf("submit: %v", err)
		}
	}

	first, _ := memory.ClaimMCPToolCall(ctx, "worker-a")
	second, _ := memory.ClaimMCPToolCall(ctx, "worker-a")
	if first.ID != "call-1" || second.ID != "call-3" {
		t.Fatalf("unexpected order: %s then %s", first.ID, second.ID)
	}
	// The interleaved entry must survive its neighbours being taken.
	if other, err := memory.ClaimMCPToolCall(ctx, "worker-b"); err != nil || other.ID != "call-2" {
		t.Fatalf("interleaved call was lost: %+v %v", other, err)
	}
}

func TestCompleteMCPToolCallRecordsTheAnswer(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	_ = memory.SubmitMCPToolCall(ctx, queued("call-1", "worker-a"))
	_, _ = memory.ClaimMCPToolCall(ctx, "worker-a")

	if err := memory.CompleteMCPToolCall(ctx, "call-1", []byte("sealed-result"), ""); err != nil {
		t.Fatalf("complete: %v", err)
	}
	call, err := memory.MCPToolCall(ctx, "call-1")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if call.State != "done" || string(call.Response) != "sealed-result" {
		t.Fatalf("unexpected call: %+v", call)
	}
}

func TestCompleteMCPToolCallCarriesAWorkerError(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	_ = memory.SubmitMCPToolCall(ctx, queued("call-1", "worker-a"))
	_, _ = memory.ClaimMCPToolCall(ctx, "worker-a")

	if err := memory.CompleteMCPToolCall(ctx, "call-1", nil, "server exited"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	call, _ := memory.MCPToolCall(ctx, "call-1")
	if call.State != "done" || call.Error != "server exited" {
		t.Fatalf("unexpected call: %+v", call)
	}
}

// An approved tool must not run once nothing is waiting for its result.
func TestAbandonMCPToolCallStopsAnUnclaimedCall(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	_ = memory.SubmitMCPToolCall(ctx, queued("call-1", "worker-a"))

	if err := memory.AbandonMCPToolCall(ctx, "call-1"); err != nil {
		t.Fatalf("abandon: %v", err)
	}
	if _, err := memory.ClaimMCPToolCall(ctx, "worker-a"); err == nil {
		t.Fatal("an abandoned call was handed to a worker")
	}
	if err := memory.CompleteMCPToolCall(ctx, "call-1", []byte("late"), ""); err == nil {
		t.Fatal("an abandoned call accepted a result")
	}
}

// A call already running cannot be recalled, so abandoning it must not pretend
// otherwise; the worker's result is still accepted.
func TestAbandonMCPToolCallLeavesAClaimedCallAlone(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	_ = memory.SubmitMCPToolCall(ctx, queued("call-1", "worker-a"))
	_, _ = memory.ClaimMCPToolCall(ctx, "worker-a")

	_ = memory.AbandonMCPToolCall(ctx, "call-1")
	if err := memory.CompleteMCPToolCall(ctx, "call-1", []byte("sealed"), ""); err != nil {
		t.Fatalf("a claimed call refused its own result: %v", err)
	}
}

func TestDeleteMCPToolCallRemovesTheCiphertext(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	_ = memory.SubmitMCPToolCall(ctx, queued("call-1", "worker-a"))

	if err := memory.DeleteMCPToolCall(ctx, "call-1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := memory.MCPToolCall(ctx, "call-1"); err == nil {
		t.Fatal("the call survived deletion")
	}
}

func TestPurgeStaleMCPToolCallsClearsRowsFromADeadInstance(t *testing.T) {
	ctx := context.Background()
	memory := NewMemory()
	_ = memory.SubmitMCPToolCall(ctx, queued("call-1", "worker-a"))

	if err := memory.PurgeStaleMCPToolCalls(ctx, time.Hour); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if _, err := memory.MCPToolCall(ctx, "call-1"); err != nil {
		t.Fatal("a fresh call was purged")
	}

	if err := memory.PurgeStaleMCPToolCalls(ctx, 0); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if _, err := memory.MCPToolCall(ctx, "call-1"); err == nil {
		t.Fatal("a stale call survived the purge")
	}
}

func TestMCPToolCallReportsAnUnknownID(t *testing.T) {
	if _, err := NewMemory().MCPToolCall(context.Background(), "nope"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}
