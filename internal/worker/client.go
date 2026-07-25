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
)

var ErrNoJob = errors.New("no runtime job available")

type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

func NewClient(baseURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"), token: token,
		http: &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *Client) request(ctx context.Context, method, path string, input, output any) error {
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
	response, err := c.http.Do(request)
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

func (c *Client) State(ctx context.Context, sessionID, workerID string, state domain.SessionState, message string) (domain.Session, error) {
	var response struct {
		Session domain.Session `json:"session"`
	}
	err := c.request(ctx, http.MethodPost, "/internal/v1/runtime/sessions/"+sessionID+"/state", map[string]any{
		"state": state, "workerId": workerID, "message": message,
	}, &response)
	return response.Session, err
}
