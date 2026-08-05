package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/tracing"
	"github.com/google/uuid"
)

func toolMatches(items []string, tool string) bool {
	for _, item := range items {
		if item == "*" || item == tool {
			return true
		}
	}
	return false
}

func (s *Server) agentMCPToolCall(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authenticateAgentRequest(w, r)
	if !ok {
		return
	}
	agent, err := s.store.AgentVersion(r.Context(), session.AgentVersionID)
	if err != nil {
		writeError(w, http.StatusNotFound, "agent_not_found", "Agent version was not found.")
		return
	}
	serverID, toolName := r.PathValue("serverID"), r.PathValue("toolName")
	var binding *domain.MCPBinding
	for index := range agent.Manifest.MCPServers {
		candidate := &agent.Manifest.MCPServers[index]
		if candidate.ServerRef == serverID {
			binding = candidate
			break
		}
	}
	if binding == nil || !toolMatches(binding.Tools.Allow, toolName) {
		writeError(w, http.StatusForbidden, "mcp_tool_not_allowed", "The MCP tool is not allowed by this Agent Manifest.")
		return
	}
	server, err := s.store.MCPServer(r.Context(), serverID)
	if err != nil || server.OrganizationID != session.OrganizationID {
		writeError(w, http.StatusNotFound, "mcp_server_not_found", "MCP server was not found.")
		return
	}
	if server.Transport != "streamable-http" && server.Transport != "sse" && server.Transport != "stdio" {
		writeError(w, http.StatusNotImplemented, "mcp_transport_unsupported", "Unsupported MCP transport.")
		return
	}
	var input struct {
		Arguments  json.RawMessage `json:"arguments"`
		ApprovalID string          `json:"approvalId"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if len(input.Arguments) == 0 {
		input.Arguments = json.RawMessage(`{}`)
	}
	if !json.Valid(input.Arguments) {
		writeError(w, http.StatusBadRequest, "invalid_arguments", "MCP tool arguments must be valid JSON.")
		return
	}
	approvalToolName := "mcp:" + serverID + ":" + toolName
	if toolMatches(binding.Tools.RequireApproval, toolName) {
		if input.ApprovalID == "" {
			approvalID := uuid.NewString()
			contextPayload, _ := json.Marshal(map[string]any{
				"serverId": serverID, "serverName": server.Name,
				"toolName": toolName, "arguments": input.Arguments,
			})
			approval := domain.Approval{
				ID: approvalID, SessionID: session.ID, ToolName: approvalToolName,
				Message: "Allow MCP tool " + server.Name + " / " + toolName + "?",
				Status:  "pending", RequestedAt: time.Now().UTC(), Context: contextPayload,
			}
			if err := s.store.CreateApproval(r.Context(), approval); err != nil {
				writeError(w, http.StatusInternalServerError, "approval_failed", err.Error())
				return
			}
			payload, _ := json.Marshal(map[string]any{
				"approvalId": approvalID, "toolName": approvalToolName,
				"message": approval.Message, "context": json.RawMessage(contextPayload),
			})
			_, _ = s.appendEvent(r.Context(), session.ID, "approval.requested",
				domain.EventActor{Type: "system"}, payload, "")
			if session.State == domain.SessionRunning {
				_, _ = s.transitionSession(r.Context(), session.ID, session.Version, domain.SessionWaitingApproval, "")
			}
			// Counted alongside executions: an Agent blocked on a human is a
			// different failure to explain than one blocked on a broken server.
			s.metrics.mcpCalls.With(server.Transport, "approval_required").Inc()
			writeJSON(w, http.StatusPreconditionRequired, map[string]any{
				"approvalRequired": true, "approvalId": approvalID,
			})
			return
		}
		approval, err := s.store.Approval(r.Context(), input.ApprovalID)
		if err != nil || approval.SessionID != session.ID || approval.ToolName != approvalToolName {
			writeError(w, http.StatusForbidden, "approval_invalid", "The MCP approval is invalid.")
			return
		}
		if approval.Status != "resolved" || approval.Decision != "approved" {
			writeError(w, http.StatusForbidden, "approval_required", "The MCP tool call was not approved.")
			return
		}
	}

	credential, ok := s.mcpCredential(w, r, server)
	if !ok {
		return
	}
	defer zeroBytes(credential)

	requestID := uuid.NewString()
	callPayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": requestID, "method": "tools/call",
		"params": map[string]any{"name": toolName, "arguments": json.RawMessage(input.Arguments)},
	})
	started, _ := json.Marshal(map[string]any{
		"serverId": serverID, "serverName": server.Name, "toolName": toolName,
		"transport": server.Transport,
	})
	_, _ = s.appendEvent(r.Context(), session.ID, "mcp.tool.started",
		domain.EventActor{Type: "system"}, started, "")

	dispatched := time.Now()
	// One span for the call whatever the transport, so a slow tool reads the
	// same way whether it is an HTTP server or a container the Worker ran.
	callCtx, callSpan := s.tracer.Start(r.Context(), "mcp.tools/call", tracing.KindClient,
		append(sessionAttributes(session.ID, session.OrganizationID),
			tracing.String("mcp.transport", server.Transport),
			tracing.String("mcp.tool.name", toolName))...)
	r = r.WithContext(callCtx)
	var rpcResponse map[string]any
	var callErr error
	switch server.Transport {
	case "stdio":
		rpcResponse, callErr = s.callMCPOverStdio(r, session, server, credential, requestID, toolName, input.Arguments)
	case "sse":
		rpcResponse, callErr = callMCPOverSSE(callCtx, server, credential, requestID, callPayload)
	default:
		rpcResponse, callErr = callMCPOverHTTP(callCtx, server, credential, callPayload)
	}
	callSpan.RecordError(callErr)
	callSpan.End()
	s.metrics.mcpTime.With(server.Transport).Observe(time.Since(dispatched).Seconds())
	if callErr != nil {
		s.metrics.mcpCalls.With(server.Transport, "error").Inc()
		s.recordMCPFailure(r, session.ID, serverID, toolName, callErr.Error())
		writeError(w, http.StatusBadGateway, "mcp_server_error", callErr.Error())
		return
	}
	if rpcError, exists := rpcResponse["error"]; exists {
		// The transport worked and the tool refused. Separating the two is what
		// tells a broken MCP server apart from an Agent calling it wrongly.
		s.metrics.mcpCalls.With(server.Transport, "tool_error").Inc()
		s.recordMCPFailure(r, session.ID, serverID, toolName, fmt.Sprint(rpcError))
		writeJSON(w, http.StatusBadGateway, rpcResponse)
		return
	}
	s.metrics.mcpCalls.With(server.Transport, "ok").Inc()
	completed, _ := json.Marshal(map[string]any{
		"serverId": serverID, "serverName": server.Name, "toolName": toolName,
		"requestId": requestID,
	})
	_, _ = s.appendEvent(r.Context(), session.ID, "mcp.tool.completed",
		domain.EventActor{Type: "system"}, completed, "")
	writeJSON(w, http.StatusOK, rpcResponse)
}

const mcpCallTimeout = 60 * time.Second

// mcpCredential decrypts the server's optional Secret Store reference inside
// the trusted Control Plane. A registered but unreadable secret is an error
// rather than a silent downgrade to an unauthenticated call.
func (s *Server) mcpCredential(w http.ResponseWriter, r *http.Request, server domain.MCPServer) ([]byte, bool) {
	if server.SecretID == "" {
		return nil, true
	}
	secret, err := s.store.Secret(r.Context(), server.SecretID)
	if err != nil || secret.OrganizationID != server.OrganizationID {
		writeError(w, http.StatusBadGateway, "mcp_credential_unavailable", "The MCP credential is unavailable.")
		return nil, false
	}
	value, err := s.secrets.Decrypt(secret.Ciphertext, secret.OrganizationID+":"+secret.ID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "mcp_credential_unavailable", "The MCP credential could not be decrypted.")
		return nil, false
	}
	return value, true
}

func applyMCPCredential(request *http.Request, credential []byte) {
	if len(credential) > 0 {
		request.Header.Set("Authorization", "Bearer "+string(credential))
	}
}

func decodeRPC(body []byte) (map[string]any, error) {
	var rpcResponse map[string]any
	if err := json.Unmarshal(body, &rpcResponse); err != nil {
		return nil, errors.New("MCP server returned invalid JSON.")
	}
	return rpcResponse, nil
}

// callMCPOverHTTP performs a streamable HTTP tools/call: a single POST whose
// body carries the JSON-RPC response.
func callMCPOverHTTP(ctx context.Context, server domain.MCPServer, credential, payload []byte) (map[string]any, error) {
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, server.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("MCP server request could not be built.")
	}
	upstream.Header.Set("Content-Type", "application/json")
	upstream.Header.Set("Accept", "application/json")
	applyMCPCredential(upstream, credential)
	tracing.Inject(ctx, upstream.Header)

	response, err := (&http.Client{Timeout: mcpCallTimeout}).Do(upstream)
	if err != nil {
		return nil, errors.New("MCP server request failed.")
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if err != nil || !json.Valid(body) {
		return nil, errors.New("MCP server returned invalid JSON.")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("MCP server returned status %d.", response.StatusCode)
	}
	return decodeRPC(body)
}

// resolveMCPMessageEndpoint resolves the URI advertised by an SSE server's
// `endpoint` event against the administrator-configured base URL.
//
// The advertised value is untrusted: a compromised MCP server could point it at
// an internal address and use the Control Plane as an SSRF pivot. Only the path
// and query may differ, so the request cannot leave the registered origin.
func resolveMCPMessageEndpoint(base, advertised string) (string, error) {
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", errors.New("MCP server endpoint is not a valid URL.")
	}
	target, err := url.Parse(strings.TrimSpace(advertised))
	if err != nil {
		return "", errors.New("MCP server advertised an invalid message endpoint.")
	}
	resolved := baseURL.ResolveReference(target)
	if resolved.Scheme != baseURL.Scheme || resolved.Host != baseURL.Host {
		return "", errors.New("MCP server advertised a message endpoint outside its registered origin.")
	}
	return resolved.String(), nil
}

// callMCPOverSSE performs a tools/call over the HTTP+SSE transport: open the
// event stream, learn the message endpoint from its first `endpoint` event,
// POST the request there, then read the stream until the matching id arrives.
func callMCPOverSSE(ctx context.Context, server domain.MCPServer, credential []byte, requestID string, payload []byte) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpCallTimeout)
	defer cancel()

	stream, err := http.NewRequestWithContext(ctx, http.MethodGet, server.Endpoint, nil)
	if err != nil {
		return nil, errors.New("MCP server request could not be built.")
	}
	stream.Header.Set("Accept", "text/event-stream")
	stream.Header.Set("Cache-Control", "no-cache")
	applyMCPCredential(stream, credential)
	tracing.Inject(ctx, stream.Header)

	// No client timeout: the stream is long-lived and bounded by ctx instead.
	response, err := (&http.Client{}).Do(stream)
	if err != nil {
		return nil, errors.New("MCP server event stream could not be opened.")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("MCP server returned status %d.", response.StatusCode)
	}

	posted := make(chan error, 1)
	var postOnce sync.Once
	for event, err := range sseEvents(response.Body) {
		if err != nil {
			return nil, err
		}
		switch event.name {
		case "endpoint":
			target, resolveErr := resolveMCPMessageEndpoint(server.Endpoint, event.data)
			if resolveErr != nil {
				return nil, resolveErr
			}
			postOnce.Do(func() {
				// Posted concurrently so a server that answers before the POST
				// completes cannot deadlock against our own stream reader.
				go func() { posted <- postMCPMessage(ctx, target, credential, payload) }()
			})
		case "message", "":
			rpcResponse, decodeErr := decodeRPC([]byte(event.data))
			if decodeErr != nil {
				return nil, decodeErr
			}
			if id, _ := rpcResponse["id"].(string); id == requestID {
				return rpcResponse, nil
			}
		}
		select {
		case postErr := <-posted:
			if postErr != nil {
				return nil, postErr
			}
		default:
		}
	}
	if ctx.Err() != nil {
		return nil, errors.New("MCP server did not answer before the timeout.")
	}
	return nil, errors.New("MCP server closed the event stream without answering.")
}

func postMCPMessage(ctx context.Context, target string, credential, payload []byte) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return errors.New("MCP server request could not be built.")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	tracing.Inject(ctx, request.Header)
	applyMCPCredential(request, credential)

	response, err := (&http.Client{Timeout: mcpCallTimeout}).Do(request)
	if err != nil {
		return errors.New("MCP server request failed.")
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 2<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("MCP server returned status %d.", response.StatusCode)
	}
	return nil
}

type sseEvent struct {
	name string
	data string
}

// sseEvents decodes a text/event-stream into discrete events. Only the fields
// this transport needs are interpreted; comments, ids, and retry hints are
// skipped. The stream is size-bounded so a hostile server cannot exhaust memory.
func sseEvents(body io.Reader) iter.Seq2[sseEvent, error] {
	return func(yield func(sseEvent, error) bool) {
		scanner := bufio.NewScanner(io.LimitReader(body, 8<<20))
		scanner.Buffer(make([]byte, 0, 64<<10), 2<<20)
		var event sseEvent
		var data []string
		for scanner.Scan() {
			line := strings.TrimSuffix(scanner.Text(), "\r")
			if line == "" {
				if len(data) > 0 {
					event.data = strings.Join(data, "\n")
					if !yield(event, nil) {
						return
					}
				}
				event, data = sseEvent{}, nil
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			field, value, found := strings.Cut(line, ":")
			if !found {
				field, value = line, ""
			}
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				event.name = value
			case "data":
				data = append(data, value)
			}
		}
		if err := scanner.Err(); err != nil {
			yield(sseEvent{}, errors.New("MCP server event stream failed."))
		}
	}
}

func (s *Server) recordMCPFailure(r *http.Request, sessionID, serverID, toolName, message string) {
	payload, _ := json.Marshal(map[string]string{
		"serverId": serverID, "toolName": toolName, "message": strings.TrimSpace(message),
	})
	_, _ = s.appendEvent(r.Context(), sessionID, "mcp.tool.failed",
		domain.EventActor{Type: "system"}, payload, "")
}
