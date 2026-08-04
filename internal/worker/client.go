package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/tracing"
)

var ErrNoJob = errors.New("no runtime job available")

type Client struct {
	baseURL string
	token   string
	http    *http.Client
	// longPoll has no client deadline; its calls are bounded by their context.
	longPoll *http.Client
}

func NewClient(baseURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"), token: token,
		http:     &http.Client{Timeout: 15 * time.Second},
		longPoll: &http.Client{},
	}
}

func (c *Client) request(ctx context.Context, method, path string, input, output any) error {
	return c.requestWith(ctx, c.http, method, path, input, output)
}

func (c *Client) requestWith(ctx context.Context, client *http.Client, method, path string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	if input != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	// Whatever trace the Worker is currently continuing — a claimed Session or
	// a claimed tool call — reaches the Control Plane on every report about it.
	tracing.Inject(ctx, request.Header)
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNoContent {
		return ErrNoJob
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, 16<<10))
		return fmt.Errorf("%s %s: status %d: %s", method, path, response.StatusCode, strings.TrimSpace(string(data)))
	}
	if output != nil {
		return json.NewDecoder(response.Body).Decode(output)
	}
	return nil
}

func (c *Client) Claim(ctx context.Context, workerID, runnerID string, leaseSeconds int) (domain.RuntimeJob, error) {
	var job domain.RuntimeJob
	err := c.request(ctx, http.MethodPost, "/internal/v1/runtime/jobs/claim", map[string]any{
		"workerId": workerID, "runnerId": runnerID, "leaseSeconds": leaseSeconds,
	}, &job)
	return job, err
}

func (c *Client) Recover(ctx context.Context, workerID, runnerID string, leaseSeconds int) (domain.RuntimeJob, error) {
	var job domain.RuntimeJob
	err := c.request(ctx, http.MethodPost, "/internal/v1/runtime/jobs/recover", map[string]any{
		"workerId": workerID, "runnerId": runnerID, "leaseSeconds": leaseSeconds,
	}, &job)
	return job, err
}

func (c *Client) Heartbeat(ctx context.Context, workerID, runnerID string, leaseSeconds int) error {
	err := c.request(ctx, http.MethodPost, "/internal/v1/runtime/workers/"+workerID+"/heartbeat", map[string]any{
		"runnerId": runnerID, "leaseSeconds": leaseSeconds,
	}, nil)
	if errors.Is(err, ErrNoJob) {
		return nil
	}
	return err
}

func (c *Client) Requeue(ctx context.Context, sessionID, workerID, message string) (domain.Session, error) {
	var response struct {
		Session domain.Session `json:"session"`
	}
	err := c.request(ctx, http.MethodPost, "/internal/v1/runtime/sessions/"+sessionID+"/requeue", map[string]string{
		"workerId": workerID, "message": message,
	}, &response)
	return response.Session, err
}

func (c *Client) Session(ctx context.Context, sessionID string) (domain.Session, error) {
	var session domain.Session
	err := c.request(ctx, http.MethodGet, "/internal/v1/runtime/sessions/"+sessionID, nil, &session)
	return session, err
}

// ClaimMCPExec long-polls for a stdio MCP tool call the Control Plane has
// already authorized for a Session this worker owns. Returns ErrNoJob when the
// poll window closes with nothing to run.
func (c *Client) ClaimMCPExec(ctx context.Context, workerID string) (StdioToolCall, error) {
	var call StdioToolCall
	// Outlives the server's long-poll hold so a quiet window is not an error.
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	err := c.requestWith(ctx, c.longPoll, http.MethodPost, "/internal/v1/runtime/mcp/claim",
		map[string]string{"workerId": workerID}, &call)
	return call, err
}

func (c *Client) CompleteMCPExec(ctx context.Context, execID string, response json.RawMessage, callErr error) error {
	payload := map[string]any{}
	if callErr != nil {
		payload["error"] = callErr.Error()
	} else {
		payload["response"] = response
	}
	err := c.request(ctx, http.MethodPost, "/internal/v1/runtime/mcp/"+execID+"/result", payload, nil)
	if errors.Is(err, ErrNoJob) {
		return nil
	}
	return err
}

func (c *Client) State(ctx context.Context, sessionID, workerID string, state domain.SessionState, message string) (domain.Session, error) {
	var response struct {
		Session domain.Session `json:"session"`
	}
	err := c.request(ctx, http.MethodPost, "/internal/v1/runtime/sessions/"+sessionID+"/state", map[string]any{
		"state": state, "workerId": workerID, "message": message,
	}, &response)
	return response.Session, err
}
