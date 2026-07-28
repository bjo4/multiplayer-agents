package httpapi

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func request(id, sessionID string) MCPExecRequest {
	return MCPExecRequest{ID: id, SessionID: sessionID, Image: "tool:local"}
}

func TestExecQueueOnlyReleasesWorkToTheOwningWorker(t *testing.T) {
	queue := newMCPExecQueue()
	queue.submit(request("exec-1", "s-1"), "worker-a")

	if _, ok := queue.claim("worker-b"); ok {
		t.Fatal("a worker claimed a call for a Session it does not own")
	}
	claimed, ok := queue.claim("worker-a")
	if !ok || claimed.ID != "exec-1" {
		t.Fatalf("owning worker did not claim its call: %+v %v", claimed, ok)
	}
	if _, ok := queue.claim("worker-a"); ok {
		t.Fatal("the same call was claimed twice")
	}
}

func TestExecQueueIsFirstInFirstOutPerWorker(t *testing.T) {
	queue := newMCPExecQueue()
	queue.submit(request("exec-1", "s-1"), "worker-a")
	queue.submit(request("exec-2", "s-2"), "worker-b")
	queue.submit(request("exec-3", "s-3"), "worker-a")

	first, _ := queue.claim("worker-a")
	second, _ := queue.claim("worker-a")
	if first.ID != "exec-1" || second.ID != "exec-3" {
		t.Fatalf("unexpected order: %s then %s", first.ID, second.ID)
	}
	// The interleaved entry must survive its neighbours being taken.
	if other, ok := queue.claim("worker-b"); !ok || other.ID != "exec-2" {
		t.Fatalf("interleaved call was lost: %+v %v", other, ok)
	}
}

func TestExecQueueDeliversTheWorkerResult(t *testing.T) {
	queue := newMCPExecQueue()
	entry := queue.submit(request("exec-1", "s-1"), "worker-a")
	if _, ok := queue.claim("worker-a"); !ok {
		t.Fatal("claim failed")
	}

	go queue.complete("exec-1", MCPExecResult{Response: json.RawMessage(`{"id":"req-1"}`)})

	body, err := queue.wait(context.Background(), entry, time.Second)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if string(body) != `{"id":"req-1"}` {
		t.Fatalf("unexpected response: %s", body)
	}
}

func TestExecQueueSurfacesTheWorkerError(t *testing.T) {
	queue := newMCPExecQueue()
	entry := queue.submit(request("exec-1", "s-1"), "worker-a")
	queue.claim("worker-a")

	go queue.complete("exec-1", MCPExecResult{Error: "stdio MCP server exited without answering"})

	if _, err := queue.wait(context.Background(), entry, time.Second); err == nil ||
		err.Error() != "stdio MCP server exited without answering" {
		t.Fatalf("worker error did not reach the caller: %v", err)
	}
}

// A caller that times out must not leave the entry behind, or a late worker
// result would deliver into a channel nobody reads.
func TestExecQueueForgetsAbandonedCalls(t *testing.T) {
	queue := newMCPExecQueue()
	entry := queue.submit(request("exec-1", "s-1"), "worker-a")
	queue.claim("worker-a")

	if _, err := queue.wait(context.Background(), entry, 10*time.Millisecond); err == nil {
		t.Fatal("expected a timeout")
	}
	if queue.complete("exec-1", MCPExecResult{Response: json.RawMessage(`{}`)}) {
		t.Fatal("a result was accepted for an abandoned call")
	}
}

func TestExecQueueDropsUnclaimedCallWhenTheCallerCancels(t *testing.T) {
	queue := newMCPExecQueue()
	entry := queue.submit(request("exec-1", "s-1"), "worker-a")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := queue.wait(ctx, entry, time.Second); err != errMCPExecCancelled {
		t.Fatalf("expected the cancellation error, got %v", err)
	}
	if _, ok := queue.claim("worker-a"); ok {
		t.Fatal("a cancelled call was still handed to a worker")
	}
}

func TestExecQueueAwaitWakesOnSubmit(t *testing.T) {
	queue := newMCPExecQueue()
	go func() {
		time.Sleep(20 * time.Millisecond)
		queue.submit(request("exec-1", "s-1"), "worker-a")
	}()

	started := time.Now()
	claimed, ok := queue.await(context.Background(), "worker-a", 2*time.Second)
	if !ok || claimed.ID != "exec-1" {
		t.Fatalf("await did not return the submitted call: %+v %v", claimed, ok)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Errorf("await did not wake promptly; took %s", elapsed)
	}
}

func TestExecQueueAwaitGivesUpWhenTheWindowCloses(t *testing.T) {
	queue := newMCPExecQueue()
	queue.submit(request("exec-1", "s-1"), "worker-a")

	if _, ok := queue.await(context.Background(), "worker-b", 30*time.Millisecond); ok {
		t.Fatal("await returned work belonging to another worker")
	}
}
