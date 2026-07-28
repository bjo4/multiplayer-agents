package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/google/uuid"
)

// The Control Plane holds every decrypted tenant secret, so it never spawns an
// administrator-supplied process. A stdio tools/call is authorized here and
// executed by the runtime worker that already owns the Session's container.
//
// Workers only poll; they are not addressable. The call is therefore parked
// here until the owning worker claims it, and the Agent's HTTP request blocks
// on the result.
//
// The queue is in-memory, so a stdio call is bound to the Control Plane
// instance that accepted it. That is consistent with the current
// single-instance deployment; horizontal scale needs this moved into
// PostgreSQL or the broker alongside the other HA work.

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
}

// MCPExecResult is what the worker reports back.
type MCPExecResult struct {
	Response json.RawMessage `json:"response"`
	Error    string          `json:"error"`
}

var errMCPExecCancelled = errors.New("the MCP tool call was cancelled before a worker ran it")

type pendingExec struct {
	request  MCPExecRequest
	workerID string
	result   chan MCPExecResult
}

type mcpExecQueue struct {
	mu       sync.Mutex
	pending  []*pendingExec
	inFlight map[string]*pendingExec
	// arrived is closed and replaced whenever work is enqueued, which wakes
	// every long-polling worker without giving any of them a private channel.
	arrived chan struct{}
}

func newMCPExecQueue() *mcpExecQueue {
	return &mcpExecQueue{
		inFlight: map[string]*pendingExec{},
		arrived:  make(chan struct{}),
	}
}

func (q *mcpExecQueue) submit(request MCPExecRequest, workerID string) *pendingExec {
	entry := &pendingExec{request: request, workerID: workerID, result: make(chan MCPExecResult, 1)}
	q.mu.Lock()
	q.pending = append(q.pending, entry)
	close(q.arrived)
	q.arrived = make(chan struct{})
	q.mu.Unlock()
	return entry
}

// claim removes the oldest queued call belonging to this worker.
func (q *mcpExecQueue) claim(workerID string) (MCPExecRequest, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for index, entry := range q.pending {
		if entry.workerID != workerID {
			continue
		}
		q.pending = append(q.pending[:index], q.pending[index+1:]...)
		q.inFlight[entry.request.ID] = entry
		return entry.request, true
	}
	return MCPExecRequest{}, false
}

// await blocks until a matching call is queued, the context ends, or the
// long-poll window closes.
func (q *mcpExecQueue) await(ctx context.Context, workerID string, hold time.Duration) (MCPExecRequest, bool) {
	deadline := time.After(hold)
	for {
		if request, ok := q.claim(workerID); ok {
			return request, true
		}
		q.mu.Lock()
		arrived := q.arrived
		q.mu.Unlock()
		select {
		case <-arrived:
		case <-deadline:
			return MCPExecRequest{}, false
		case <-ctx.Done():
			return MCPExecRequest{}, false
		}
	}
}

func (q *mcpExecQueue) complete(execID string, result MCPExecResult) bool {
	q.mu.Lock()
	entry, ok := q.inFlight[execID]
	delete(q.inFlight, execID)
	q.mu.Unlock()
	if !ok {
		return false
	}
	entry.result <- result
	return true
}

// abandon drops a call whose caller gave up, so a late worker result does not
// leak an entry.
func (q *mcpExecQueue) abandon(entry *pendingExec) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.inFlight, entry.request.ID)
	for index, candidate := range q.pending {
		if candidate == entry {
			q.pending = append(q.pending[:index], q.pending[index+1:]...)
			break
		}
	}
}

// wait blocks for the worker's answer.
func (q *mcpExecQueue) wait(ctx context.Context, entry *pendingExec, timeout time.Duration) (json.RawMessage, error) {
	select {
	case result := <-entry.result:
		if result.Error != "" {
			return nil, errors.New(result.Error)
		}
		return result.Response, nil
	case <-time.After(timeout):
		q.abandon(entry)
		return nil, errors.New("The MCP tool call timed out before the runtime answered.")
	case <-ctx.Done():
		q.abandon(entry)
		return nil, errMCPExecCancelled
	}
}

func newExecID() string { return uuid.NewString() }

// stdioCredentialEnv is where a bound Secret is delivered. stdio servers read
// credentials from the environment, and a fixed name keeps the value out of the
// command line, where it would be visible in the host process list.
const stdioCredentialEnv = "MCP_CREDENTIAL"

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

	entry := s.mcpExecs.submit(MCPExecRequest{
		ID:         newExecID(),
		SessionID:  session.ID,
		ServerID:   server.ID,
		Image:      server.Image,
		Command:    server.Command,
		Env:        env,
		ProxyToken: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "),
		RequestID:  requestID,
		Params:     params,
		TimeoutSec: int(mcpCallTimeout / time.Second),
	}, session.WorkerID)

	body, err := s.mcpExecQueueWait(r.Context(), entry)
	if err != nil {
		return nil, err
	}
	return decodeRPC(body)
}

func (s *Server) mcpExecQueueWait(ctx context.Context, entry *pendingExec) (json.RawMessage, error) {
	// Slightly beyond the worker's own budget so its error surfaces first.
	return s.mcpExecs.wait(ctx, entry, mcpCallTimeout+15*time.Second)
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
	request, ok := s.mcpExecs.await(r.Context(), input.WorkerID, 20*time.Second)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, request)
}

func (s *Server) completeMCPExec(w http.ResponseWriter, r *http.Request) {
	var input MCPExecResult
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if !s.mcpExecs.complete(r.PathValue("execID"), input) {
		// The caller already gave up; nothing is waiting for this.
		writeError(w, http.StatusNotFound, "exec_not_found", "No MCP tool call is waiting for this result.")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
