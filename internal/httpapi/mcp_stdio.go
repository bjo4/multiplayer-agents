package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/store"
	"github.com/bjo4/multiplayer-agents/internal/tracing"
	"github.com/google/uuid"
)

// The Control Plane holds every decrypted tenant secret, so it never spawns an
// administrator-supplied process. A stdio tools/call is authorized here and
// executed by the runtime worker that already owns the Session's container.
//
// Workers only poll and are not addressable, so the call is parked in
// PostgreSQL until the owning worker claims it. Any Control Plane instance can
// hand it over and any instance can record the result, which is what lets more
// than one instance run at a time.
//
// The queue is polled rather than pushed. A stdio call already pays container
// startup, so a sub-second poll interval is not the cost that matters, and
// polling avoids depending on the broker for something that must not be lost:
// NATS core delivery is at-most-once.

const (
	mcpExecPoll        = 250 * time.Millisecond
	mcpExecClaimWindow = 20 * time.Second
	mcpExecRetention   = time.Hour
	// stdioCredentialEnv is where a bound Secret is delivered. stdio servers
	// read credentials from the environment, and a fixed name keeps the value
	// off the command line, where it would show in the host process list.
	stdioCredentialEnv = "MCP_CREDENTIAL"
)

// MCPExecRequest is the unit of work handed to a runtime worker.
type MCPExecRequest struct {
	ID        string            `json:"id"`
	SessionID string            `json:"sessionId"`
	ServerID  string            `json:"serverId"`
	Image     string            `json:"image"`
	Command   []string          `json:"command"`
	Env       map[string]string `json:"env"`
	// ProxyToken is the calling Session's Agent token. The worker gives the
	// tool container the same authenticated egress proxy as the Agent, so the
	// Manifest network allowlist governs it too.
	ProxyToken string          `json:"proxyToken"`
	RequestID  string          `json:"requestId"`
	Params     json.RawMessage `json:"params"`
	TimeoutSec int             `json:"timeoutSeconds"`
	// TraceContext continues the caller's trace across the queue. It rides in
	// the sealed envelope rather than a column of its own because the envelope
	// already exists and is opened by the same code that writes it.
	TraceContext string `json:"traceContext,omitempty"`
}

// MCPExecResult is what the worker reports back.
type MCPExecResult struct {
	Response json.RawMessage `json:"response"`
	Error    string          `json:"error"`
}

// execAAD binds a stored envelope to its row so ciphertext cannot be moved
// between calls.
func execAAD(id string) string { return "mcp_tool_call:" + id }

// callMCPOverStdio hands an authorized tools/call to the worker that owns this
// Session and blocks for the answer.
func (s *Server) callMCPOverStdio(
	r *http.Request,
	session domain.Session,
	server domain.MCPServer,
	credential []byte,
	requestID, toolName string,
	arguments json.RawMessage,
) (map[string]any, error) {
	if session.WorkerID == "" {
		return nil, errors.New("No runtime worker currently owns this Session.")
	}
	env := map[string]string{}
	if len(server.Environment) > 0 {
		var declared map[string]string
		if err := json.Unmarshal(server.Environment, &declared); err != nil {
			return nil, errors.New("The MCP server environment is not a string map.")
		}
		maps.Copy(env, declared)
	}
	if len(credential) > 0 {
		env[stdioCredentialEnv] = string(credential)
	}
	params, err := json.Marshal(map[string]any{"name": toolName, "arguments": arguments})
	if err != nil {
		return nil, errors.New("MCP tool arguments could not be encoded.")
	}

	execID := uuid.NewString()
	payload, err := json.Marshal(MCPExecRequest{
		ID:           execID,
		SessionID:    session.ID,
		ServerID:     server.ID,
		Image:        server.Image,
		Command:      server.Command,
		Env:          env,
		ProxyToken:   strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "),
		RequestID:    requestID,
		Params:       params,
		TimeoutSec:   int(mcpCallTimeout / time.Second),
		TraceContext: tracing.Traceparent(r.Context()),
	})
	if err != nil {
		return nil, errors.New("The MCP tool call could not be encoded.")
	}
	// Encrypted at rest: this envelope carries the decrypted MCP credential and
	// the Session's Agent token.
	sealed, err := s.secrets.Encrypt(payload, execAAD(execID))
	if err != nil {
		return nil, errors.New("The MCP tool call could not be sealed.")
	}
	if err := s.store.SubmitMCPToolCall(r.Context(), domain.MCPToolCall{
		ID: execID, OrganizationID: session.OrganizationID, SessionID: session.ID,
		WorkerID: session.WorkerID, Request: sealed,
	}); err != nil {
		return nil, errors.New("The MCP tool call could not be queued.")
	}

	body, err := s.awaitMCPToolCall(r.Context(), execID)
	if err != nil {
		return nil, err
	}
	return decodeRPC(body)
}

// awaitMCPToolCall blocks until any Control Plane instance records an answer.
//
// This is the platform's one cross-instance rendezvous, so how long it takes is
// the clearest measure of whether a multi-instance deployment is healthy: the
// wait spans a Worker claiming the call, running a container, and writing the
// result back where a different instance can read it.
func (s *Server) awaitMCPToolCall(ctx context.Context, execID string) (json.RawMessage, error) {
	started := time.Now()
	defer func() { s.metrics.mcpWait.With().Observe(time.Since(started).Seconds()) }()
	deadline := time.Now().Add(mcpCallTimeout + 15*time.Second)
	ticker := time.NewTicker(mcpExecPoll)
	defer ticker.Stop()
	for {
		call, err := s.store.MCPToolCall(ctx, execID)
		if err == nil && call.State == "done" {
			defer func() {
				// The answer has been delivered; do not leave ciphertext behind.
				_ = s.store.DeleteMCPToolCall(context.WithoutCancel(ctx), execID)
			}()
			if call.Error != "" {
				return nil, errors.New(call.Error)
			}
			plaintext, err := s.secrets.Decrypt(call.Response, execAAD(execID))
			if err != nil {
				return nil, errors.New("The MCP tool result could not be read.")
			}
			return plaintext, nil
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, errors.New("The MCP tool call could not be read.")
		}
		if time.Now().After(deadline) {
			s.abandonMCPToolCall(ctx, execID)
			return nil, errors.New("The MCP tool call timed out before the runtime answered.")
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			s.abandonMCPToolCall(ctx, execID)
			return nil, errors.New("The MCP tool call was cancelled before a worker ran it.")
		}
	}
}

// abandonMCPToolCall stops an unclaimed call from running after its caller gave
// up, so an approved tool cannot fire once nothing is waiting for it.
func (s *Server) abandonMCPToolCall(ctx context.Context, execID string) {
	detached := context.WithoutCancel(ctx)
	_ = s.store.AbandonMCPToolCall(detached, execID)
}

func (s *Server) claimMCPExec(w http.ResponseWriter, r *http.Request) {
	var input struct {
		WorkerID string `json:"workerId"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if input.WorkerID == "" {
		writeError(w, http.StatusBadRequest, "invalid_worker", "A worker id is required.")
		return
	}
	// Opportunistic sweep of rows whose instance died before deleting them.
	_ = s.store.PurgeStaleMCPToolCalls(r.Context(), mcpExecRetention)

	deadline := time.Now().Add(mcpExecClaimWindow)
	ticker := time.NewTicker(mcpExecPoll)
	defer ticker.Stop()
	for {
		call, err := s.store.ClaimMCPToolCall(r.Context(), input.WorkerID)
		if err == nil {
			plaintext, decryptErr := s.secrets.Decrypt(call.Request, execAAD(call.ID))
			if decryptErr != nil {
				_ = s.store.CompleteMCPToolCall(r.Context(), call.ID, nil,
					"The MCP tool call could not be unsealed.")
				continue
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(plaintext)
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusInternalServerError, "claim_failed", "Could not read the MCP tool queue.")
			return
		}
		if time.Now().After(deadline) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		select {
		case <-ticker.C:
		case <-r.Context().Done():
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
}

func (s *Server) completeMCPExec(w http.ResponseWriter, r *http.Request) {
	var input MCPExecResult
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	execID := r.PathValue("execID")
	var sealed []byte
	if input.Error == "" {
		var err error
		sealed, err = s.secrets.Encrypt(input.Response, execAAD(execID))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "result_failed", "The MCP tool result could not be sealed.")
			return
		}
	}
	if err := s.store.CompleteMCPToolCall(r.Context(), execID, sealed, input.Error); err != nil {
		// The caller already gave up, or the call was never queued here.
		writeError(w, http.StatusNotFound, "exec_not_found", "No MCP tool call is waiting for this result.")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
