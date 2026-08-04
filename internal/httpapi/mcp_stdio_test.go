package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/broker"
	"github.com/bjo4/multiplayer-agents/internal/config"
	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/objectstore"
	"github.com/bjo4/multiplayer-agents/internal/store"
)

const (
	testCredential = "super-secret-mcp-token"
	testAgentToken = "session-agent-token-value"
)

func stdioServer(t *testing.T) (*Server, *store.Memory) {
	t.Helper()
	memory := store.NewMemory()
	objects, err := objectstore.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("object store: %v", err)
	}
	server, err := New(memory, broker.NewMemory(), objects, config.Config{
		MaxRequestBytes: 1 << 20,
	}, slog.New(slog.DiscardHandler), nil, nil)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	return server, memory
}

// submitStdioCall drives callMCPOverStdio far enough to queue the row, then
// abandons the wait so the test does not block for the full timeout.
func submitStdioCall(t *testing.T, server *Server) domain.MCPToolCall {
	t.Helper()
	request := httptest.NewRequest("POST", "/agent/v1/sessions/s-1/mcp/srv-1/tools/echo", nil)
	request.Header.Set("Authorization", "Bearer "+testAgentToken)
	ctx, cancel := context.WithCancel(request.Context())
	request = request.WithContext(ctx)

	session := domain.Session{ID: "s-1", OrganizationID: "org-1", WorkerID: "worker-a"}
	server_ := domain.MCPServer{
		ID: "srv-1", OrganizationID: "org-1", Transport: "stdio",
		Image: "tool:local", Command: []string{"server"},
		Environment: json.RawMessage(`{"DECLARED":"value"}`),
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = server.callMCPOverStdio(request, session, server_,
			[]byte(testCredential), "req-1", "echo", json.RawMessage(`{"message":"hi"}`))
	}()

	// Wait for the row to land, then release the caller.
	var queued domain.MCPToolCall
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if call, err := server.store.ClaimMCPToolCall(context.Background(), "worker-a"); err == nil {
			queued = call
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if queued.ID == "" {
		t.Fatal("the tool call was never queued")
	}
	return queued
}

// The queue row lives in shared storage, so the decrypted MCP credential and
// the Session's Agent token must not be readable there.
func TestQueuedStdioCallIsEncryptedAtRest(t *testing.T) {
	server, _ := stdioServer(t)
	queued := submitStdioCall(t, server)

	if bytes.Contains(queued.Request, []byte(testCredential)) {
		t.Error("the MCP credential was stored in the clear")
	}
	if bytes.Contains(queued.Request, []byte(testAgentToken)) {
		t.Error("the Session Agent token was stored in the clear")
	}
	if json.Valid(queued.Request) {
		t.Error("the queued request was stored as readable JSON")
	}
}

func TestQueuedStdioCallUnsealsForTheWorker(t *testing.T) {
	server, _ := stdioServer(t)
	queued := submitStdioCall(t, server)

	plaintext, err := server.secrets.Decrypt(queued.Request, execAAD(queued.ID))
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	var exec MCPExecRequest
	if err := json.Unmarshal(plaintext, &exec); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if exec.Image != "tool:local" || exec.RequestID != "req-1" {
		t.Fatalf("unexpected exec request: %+v", exec)
	}
	if exec.Env[stdioCredentialEnv] != testCredential {
		t.Errorf("the credential was not delivered as %s", stdioCredentialEnv)
	}
	// The server's declared environment must survive alongside the credential.
	if exec.Env["DECLARED"] != "value" {
		t.Errorf("the registered environment was dropped: %+v", exec.Env)
	}
	if exec.ProxyToken != testAgentToken {
		t.Error("the egress proxy token was not forwarded")
	}
}

// Ciphertext is bound to its row, so a row swapped for another must not decrypt.
func TestQueuedStdioCallCiphertextIsBoundToItsRow(t *testing.T) {
	server, _ := stdioServer(t)
	queued := submitStdioCall(t, server)

	if _, err := server.secrets.Decrypt(queued.Request, execAAD("some-other-call")); err == nil {
		t.Fatal("a queued request decrypted under another call's identity")
	}
}

func TestClaimMCPExecRequiresAWorkerID(t *testing.T) {
	server, _ := stdioServer(t)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("POST", "/internal/v1/runtime/mcp/claim",
		strings.NewReader(`{"workerId":""}`))
	server.claimMCPExec(recorder, request)

	if recorder.Code != 400 {
		t.Fatalf("expected 400, got %d", recorder.Code)
	}
}

func TestCompleteMCPExecRejectsAnUnknownCall(t *testing.T) {
	server, _ := stdioServer(t)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest("POST", "/internal/v1/runtime/mcp/missing/result",
		strings.NewReader(`{"response":{"id":"req-1"}}`))
	request.SetPathValue("execID", "missing")
	server.completeMCPExec(recorder, request)

	if recorder.Code != 404 {
		t.Fatalf("expected 404 for an unknown call, got %d", recorder.Code)
	}
}

func TestCompleteMCPExecSealsTheResult(t *testing.T) {
	server, memory := stdioServer(t)
	queued := submitStdioCall(t, server)

	recorder := httptest.NewRecorder()
	body := `{"response":{"jsonrpc":"2.0","id":"req-1","result":{"secret":"` + testCredential + `"}}}`
	request := httptest.NewRequest("POST", "/internal/v1/runtime/mcp/"+queued.ID+"/result",
		strings.NewReader(body))
	request.SetPathValue("execID", queued.ID)
	server.completeMCPExec(recorder, request)

	if recorder.Code != 204 {
		t.Fatalf("expected 204, got %d: %s", recorder.Code, recorder.Body)
	}
	stored, err := memory.MCPToolCall(context.Background(), queued.ID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if bytes.Contains(stored.Response, []byte(testCredential)) {
		t.Error("the tool result was stored in the clear")
	}
	plaintext, err := server.secrets.Decrypt(stored.Response, execAAD(queued.ID))
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if !bytes.Contains(plaintext, []byte(testCredential)) {
		t.Fatalf("the sealed result did not round-trip: %s", plaintext)
	}
}
