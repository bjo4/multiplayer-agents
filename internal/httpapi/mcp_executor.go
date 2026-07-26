package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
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
	if server.Transport != "streamable-http" {
		writeError(w, http.StatusNotImplemented, "mcp_transport_unsupported", "This runtime currently executes streamable-http MCP servers.")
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
				_, _ = s.store.TransitionSession(r.Context(), session.ID, session.Version, domain.SessionWaitingApproval, "")
			}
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

	requestID := uuid.NewString()
	callPayload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": requestID, "method": "tools/call",
		"params": map[string]any{"name": toolName, "arguments": json.RawMessage(input.Arguments)},
	})
	started, _ := json.Marshal(map[string]any{
		"serverId": serverID, "serverName": server.Name, "toolName": toolName,
	})
	_, _ = s.appendEvent(r.Context(), session.ID, "mcp.tool.started",
		domain.EventActor{Type: "system"}, started, "")
	upstream, err := http.NewRequestWithContext(r.Context(), http.MethodPost, server.Endpoint, bytes.NewReader(callPayload))
	if err != nil {
		writeError(w, http.StatusBadGateway, "mcp_request_failed", err.Error())
		return
	}
	upstream.Header.Set("Content-Type", "application/json")
	upstream.Header.Set("Accept", "application/json")
	response, err := (&http.Client{Timeout: 60 * time.Second}).Do(upstream)
	if err != nil {
		s.recordMCPFailure(r, session.ID, serverID, toolName, "MCP server request failed.")
		writeError(w, http.StatusBadGateway, "mcp_server_error", "MCP server request failed.")
		return
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if err != nil || !json.Valid(body) {
		s.recordMCPFailure(r, session.ID, serverID, toolName, "MCP server returned invalid JSON.")
		writeError(w, http.StatusBadGateway, "mcp_server_error", "MCP server returned invalid JSON.")
		return
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		s.recordMCPFailure(r, session.ID, serverID, toolName, fmt.Sprintf("MCP server returned status %d.", response.StatusCode))
		writeError(w, http.StatusBadGateway, "mcp_server_error", fmt.Sprintf("MCP server returned status %d.", response.StatusCode))
		return
	}
	var rpcResponse map[string]any
	if err := json.Unmarshal(body, &rpcResponse); err != nil {
		writeError(w, http.StatusBadGateway, "mcp_server_error", "MCP server returned invalid JSON.")
		return
	}
	if rpcError, exists := rpcResponse["error"]; exists {
		s.recordMCPFailure(r, session.ID, serverID, toolName, fmt.Sprint(rpcError))
		writeJSON(w, http.StatusBadGateway, rpcResponse)
		return
	}
	completed, _ := json.Marshal(map[string]any{
		"serverId": serverID, "serverName": server.Name, "toolName": toolName,
		"requestId": requestID,
	})
	_, _ = s.appendEvent(r.Context(), session.ID, "mcp.tool.completed",
		domain.EventActor{Type: "system"}, completed, "")
	writeJSON(w, http.StatusOK, rpcResponse)
}

func (s *Server) recordMCPFailure(r *http.Request, sessionID, serverID, toolName, message string) {
	payload, _ := json.Marshal(map[string]string{
		"serverId": serverID, "toolName": toolName, "message": strings.TrimSpace(message),
	})
	_, _ = s.appendEvent(r.Context(), sessionID, "mcp.tool.failed",
		domain.EventActor{Type: "system"}, payload, "")
}
