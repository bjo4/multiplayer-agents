package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/coder/websocket"
)

// Kubernetes streams attach and exec over a channel protocol: every frame's
// first byte names a stream and the rest is payload. The apiserver has offered
// this over WebSocket for far longer than the SPDY transport kubectl used, and
// unlike SPDY it needs nothing beyond the WebSocket dependency already here.
const (
	channelStdin  = 0
	channelStdout = 1
	channelStderr = 2
	channelError  = 3
)

// v5 adds a close channel; v4 is accepted so older clusters still work. The
// data framing is identical, and this runtime never half-closes stdin.
var attachSubprotocols = []string{"v5.channel.k8s.io", "v4.channel.k8s.io"}

type attachSession struct {
	conn *websocket.Conn
}

// execIn runs a command in a container and reports whether it succeeded.
//
// The error channel carries a Status with the exit code, which is how a failed
// command is distinguished from a failed connection.
func (c *kubeClient) execIn(ctx context.Context, pod, container string, command []string) error {
	_, err := c.execCapture(ctx, pod, container, command)
	return err
}

// execCapture runs a command and returns its stdout.
func (c *kubeClient) execCapture(ctx context.Context, pod, container string, command []string) (string, error) {
	endpoint, err := url.Parse(c.baseURL + "/api/v1/namespaces/" + c.namespace +
		"/pods/" + pod + "/exec")
	if err != nil {
		return "", err
	}
	switch endpoint.Scheme {
	case "https":
		endpoint.Scheme = "wss"
	case "http":
		endpoint.Scheme = "ws"
	}
	query := endpoint.Query()
	query.Set("container", container)
	query.Set("stdout", "true")
	query.Set("stderr", "true")
	query.Set("stdin", "false")
	query.Set("tty", "false")
	for _, argument := range command {
		query.Add("command", argument)
	}
	endpoint.RawQuery = query.Encode()

	header := http.Header{}
	if c.token != "" {
		header.Set("Authorization", "Bearer "+c.token)
	}
	conn, _, err := websocket.Dial(ctx, endpoint.String(), &websocket.DialOptions{
		HTTPClient:   c.http,
		HTTPHeader:   header,
		Subprotocols: attachSubprotocols,
	})
	if err != nil {
		return "", fmt.Errorf("exec in %s: %w", pod, err)
	}
	conn.SetReadLimit(1 << 20)
	session := &attachSession{conn: conn}
	defer session.Close()

	var stdout, stderr strings.Builder
	for {
		channel, payload, err := session.Read(ctx)
		if err != nil {
			// The stream closing without an error frame means success.
			if ctx.Err() != nil {
				return stdout.String(), ctx.Err()
			}
			return stdout.String(), nil
		}
		switch channel {
		case channelStdout:
			stdout.Write(payload)
		case channelStderr:
			stderr.Write(payload)
		case channelError:
			// A zero exit status arrives as a Status with status "Success".
			status := string(payload)
			if strings.Contains(status, `"status":"Success"`) {
				return stdout.String(), nil
			}
			detail := strings.TrimSpace(stderr.String())
			if detail == "" {
				detail = strings.TrimSpace(status)
			}
			return stdout.String(), fmt.Errorf("command failed in %s: %s", pod, truncate(detail, 300))
		}
	}
}

// attachTo opens an attach stream to a container's stdin and stdout.
func (c *kubeClient) attachTo(ctx context.Context, pod, container string) (*attachSession, error) {
	endpoint, err := url.Parse(c.baseURL + "/api/v1/namespaces/" + c.namespace +
		"/pods/" + pod + "/attach")
	if err != nil {
		return nil, err
	}
	switch endpoint.Scheme {
	case "https":
		endpoint.Scheme = "wss"
	case "http":
		endpoint.Scheme = "ws"
	}
	query := endpoint.Query()
	query.Set("container", container)
	query.Set("stdin", "true")
	query.Set("stdout", "true")
	query.Set("stderr", "true")
	query.Set("tty", "false")
	endpoint.RawQuery = query.Encode()

	header := http.Header{}
	if c.token != "" {
		header.Set("Authorization", "Bearer "+c.token)
	}
	conn, _, err := websocket.Dial(ctx, endpoint.String(), &websocket.DialOptions{
		HTTPClient:   c.http,
		HTTPHeader:   header,
		Subprotocols: attachSubprotocols,
	})
	if err != nil {
		return nil, fmt.Errorf("attach to %s: %w", pod, err)
	}
	// Tool output is bounded by the caller; this only stops a hostile server
	// from forcing an unbounded single frame.
	conn.SetReadLimit(8 << 20)
	return &attachSession{conn: conn}, nil
}

func (a *attachSession) Close() {
	_ = a.conn.Close(websocket.StatusNormalClosure, "")
}

// WriteStdin sends one payload on the stdin channel.
func (a *attachSession) WriteStdin(ctx context.Context, payload []byte) error {
	frame := make([]byte, 0, len(payload)+1)
	frame = append(frame, channelStdin)
	frame = append(frame, payload...)
	return a.conn.Write(ctx, websocket.MessageBinary, frame)
}

// Read returns the next frame's channel and payload. Empty frames, which the
// apiserver sends to announce a stream, are skipped.
func (a *attachSession) Read(ctx context.Context) (byte, []byte, error) {
	for {
		_, frame, err := a.conn.Read(ctx)
		if err != nil {
			return 0, nil, err
		}
		if len(frame) == 0 {
			continue
		}
		if len(frame) == 1 {
			// Channel announcement with no payload.
			continue
		}
		return frame[0], frame[1:], nil
	}
}

// ReadStdoutLines accumulates stdout and yields complete lines to visit, which
// returns true once it has what it wants.
//
// stderr is collected separately so a server that fails can say why, and the
// error channel is surfaced as a failure rather than parsed as output.
func (a *attachSession) ReadStdoutLines(ctx context.Context, visit func(line []byte) bool) (string, error) {
	var stdout, stderr strings.Builder
	for {
		channel, payload, err := a.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return stderr.String(), ctx.Err()
			}
			// A closed stream means the container exited without answering.
			return stderr.String(), errStreamClosed
		}
		switch channel {
		case channelStdout:
			stdout.Write(payload)
			text := stdout.String()
			for {
				index := strings.IndexByte(text, '\n')
				if index < 0 {
					break
				}
				line := strings.TrimSpace(text[:index])
				text = text[index+1:]
				if line != "" && visit([]byte(line)) {
					return stderr.String(), nil
				}
			}
			stdout.Reset()
			stdout.WriteString(text)
		case channelStderr:
			stderr.Write(payload)
		case channelError:
			// The apiserver reports stream-level failures here as a Status.
			return stderr.String(), fmt.Errorf("attach stream error: %s", strings.TrimSpace(string(payload)))
		}
	}
}

var errStreamClosed = errors.New("the attach stream closed before the tool answered")
