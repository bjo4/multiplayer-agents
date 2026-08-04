package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

// StdioToolCall is one authorized MCP tools/call to execute in a container.
type StdioToolCall struct {
	ID         string            `json:"id"`
	SessionID  string            `json:"sessionId"`
	ServerID   string            `json:"serverId"`
	Image      string            `json:"image"`
	Command    []string          `json:"command"`
	Env        map[string]string `json:"env"`
	ProxyToken string            `json:"proxyToken"`
	RequestID  string            `json:"requestId"`
	Params     json.RawMessage   `json:"params"`
	TimeoutSec int               `json:"timeoutSeconds"`
	// TraceContext is the traceparent of the Agent request that asked for this
	// tool call, so the container the Worker runs joins that trace.
	TraceContext string `json:"traceContext,omitempty"`
}

// StdioLimits bound a tool container. MCP servers are not described by the
// Agent Manifest, so the runner applies its own conservative ceiling.
type StdioLimits struct {
	MemoryMB  int
	CPUs      float64
	PIDsLimit int
}

func (l StdioLimits) withDefaults() StdioLimits {
	if l.MemoryMB <= 0 {
		l.MemoryMB = 256
	}
	if l.CPUs <= 0 {
		l.CPUs = 0.5
	}
	if l.PIDsLimit <= 0 {
		l.PIDsLimit = 128
	}
	return l
}

func stdioContainerName(execID string) string { return "agent-platform-mcp-" + execID }

// mcpHandshake is the message sequence a one-shot stdio server needs: a server
// that has not completed initialize is entitled to refuse the tool call.
func mcpHandshake(call StdioToolCall) [][]byte {
	initialize, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": "initialize", "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name": "multiplayer-agent-platform", "version": "0.2.0",
			},
		},
	})
	initialized, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "method": "notifications/initialized",
	})
	toolCall, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": call.RequestID, "method": "tools/call",
		"params": json.RawMessage(call.Params),
	})
	return [][]byte{initialize, initialized, toolCall}
}

// matchRPCID reports whether a stdout line is the response to id.
func matchRPCID(line []byte, id string) (json.RawMessage, bool) {
	var envelope struct {
		ID *json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(line, &envelope); err != nil || envelope.ID == nil {
		return nil, false
	}
	var decoded string
	if err := json.Unmarshal(*envelope.ID, &decoded); err != nil || decoded != id {
		return nil, false
	}
	return json.RawMessage(line), true
}

// RunStdioTool executes one tools/call in a throwaway container.
//
// The container is unprivileged, read-only, resource capped, and joined to the
// internal runtime network with the calling Session's egress proxy, so the
// Agent Manifest's network allowlist governs it exactly as it governs the
// Agent. Nothing survives the call.
func (d Docker) RunStdioTool(ctx context.Context, call StdioToolCall, limits StdioLimits) (json.RawMessage, error) {
	if strings.TrimSpace(call.Image) == "" || len(call.Command) == 0 {
		return nil, errors.New("stdio MCP server is missing its image or command")
	}
	limits = limits.withDefaults()
	timeout := time.Duration(call.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	name := stdioContainerName(call.ID)
	proxyURL := egressProxyURL(d.ControlURL, call.SessionID, call.ProxyToken)
	controlHost := "control-plane"
	if parsed := controlHostname(d.ControlURL); parsed != "" {
		controlHost = parsed
	}

	args := []string{
		"run", "--rm", "--interactive", "--name", name,
		"--label", "agent-platform.session-id=" + call.SessionID,
		"--label", "agent-platform.mcp-server-id=" + call.ServerID,
		"--network", d.RuntimeNetwork,
		"--read-only",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges:true",
		"--pids-limit", strconv.Itoa(limits.PIDsLimit),
		"--memory", fmt.Sprintf("%dm", limits.MemoryMB),
		"--cpus", strconv.FormatFloat(limits.CPUs, 'f', -1, 64),
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=32m,mode=1777",
		"--env", "HTTP_PROXY=" + proxyURL,
		"--env", "HTTPS_PROXY=" + proxyURL,
		"--env", "http_proxy=" + proxyURL,
		"--env", "https_proxy=" + proxyURL,
		"--env", "NO_PROXY=" + controlHost + ",localhost,127.0.0.1",
		"--env", "no_proxy=" + controlHost + ",localhost,127.0.0.1",
	}
	// Sorted so the command line is deterministic and testable. Values are
	// passed through the environment, never the command line, so they do not
	// appear in the host process list.
	names := make([]string, 0, len(call.Env))
	for key := range call.Env {
		names = append(names, key)
	}
	sort.Strings(names)
	for _, key := range names {
		args = append(args, "--env", key+"="+call.Env[key])
	}
	args = append(args, call.Image)
	args = append(args, call.Command...)

	binary := d.Binary
	if binary == "" {
		binary = "docker"
	}
	command := exec.CommandContext(ctx, binary, args...)
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open stdio MCP stdin: %w", err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("open stdio MCP stdout: %w", err)
	}
	var stderr strings.Builder
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start stdio MCP server: %w", err)
	}
	// The container outlives `docker run` if we only cancel the context, so it
	// is always removed by name.
	defer func() {
		_, _ = d.command(context.WithoutCancel(ctx), "rm", "-f", name)
		_ = command.Wait()
	}()

	go func() {
		defer stdin.Close()
		for _, message := range mcpHandshake(call) {
			if _, err := stdin.Write(append(message, '\n')); err != nil {
				return
			}
		}
		// stdin stays open until the call finishes: closing it early is a
		// shutdown signal that some servers act on before answering.
		<-ctx.Done()
	}()

	scanner := bufio.NewScanner(io.LimitReader(stdout, 8<<20))
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if response, ok := matchRPCID([]byte(line), call.RequestID); ok {
			return response, nil
		}
	}
	if ctx.Err() != nil {
		return nil, errors.New("stdio MCP server did not answer before the timeout")
	}
	if detail := strings.TrimSpace(stderr.String()); detail != "" {
		return nil, fmt.Errorf("stdio MCP server exited without answering: %s", truncate(detail, 500))
	}
	return nil, errors.New("stdio MCP server exited without answering")
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "…"
}
