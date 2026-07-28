package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

func collectSSE(t *testing.T, stream string) []sseEvent {
	t.Helper()
	var events []sseEvent
	for event, err := range sseEvents(strings.NewReader(stream)) {
		if err != nil {
			t.Fatalf("unexpected stream error: %v", err)
		}
		events = append(events, event)
	}
	return events
}

func TestSSEEventsDecodesFields(t *testing.T) {
	events := collectSSE(t, "event: endpoint\ndata: /messages?s=1\n\n"+
		"event: message\ndata: {\"id\":\"a\"}\n\n")

	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d: %+v", len(events), events)
	}
	if events[0].name != "endpoint" || events[0].data != "/messages?s=1" {
		t.Errorf("endpoint event = %+v", events[0])
	}
	if events[1].name != "message" || events[1].data != `{"id":"a"}` {
		t.Errorf("message event = %+v", events[1])
	}
}

func TestSSEEventsJoinsMultilineDataAndSkipsComments(t *testing.T) {
	events := collectSSE(t, ": keep-alive\ndata: first\ndata: second\n\n")

	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	// An event with no `event:` field defaults to a message.
	if events[0].name != "" || events[0].data != "first\nsecond" {
		t.Errorf("event = %+v", events[0])
	}
}

func TestSSEEventsToleratesCarriageReturnsAndIgnoresOtherFields(t *testing.T) {
	events := collectSSE(t, "id: 7\r\nretry: 500\r\nevent: message\r\ndata: {}\r\n\r\n")

	if len(events) != 1 || events[0].name != "message" || events[0].data != "{}" {
		t.Fatalf("event = %+v", events)
	}
}

func TestSSEEventsDropsTrailingEventWithoutBlankLine(t *testing.T) {
	// A truncated stream must not surface a half-read event as if complete.
	events := collectSSE(t, "event: message\ndata: {\"id\":\"a\"}\n\nevent: message\ndata: {\"id\"")
	if len(events) != 1 {
		t.Fatalf("expected only the complete event, got %+v", events)
	}
}

func TestResolveMCPMessageEndpointAcceptsSameOrigin(t *testing.T) {
	tests := []struct{ base, advertised, want string }{
		{"https://mcp.example.test/sse", "/messages?sessionId=1", "https://mcp.example.test/messages?sessionId=1"},
		{"https://mcp.example.test/sse", "https://mcp.example.test/rpc", "https://mcp.example.test/rpc"},
		{"http://mcp.example.test:8080/sse", "/m", "http://mcp.example.test:8080/m"},
	}
	for _, test := range tests {
		got, err := resolveMCPMessageEndpoint(test.base, test.advertised)
		if err != nil {
			t.Fatalf("resolve(%q, %q): %v", test.base, test.advertised, err)
		}
		if got != test.want {
			t.Errorf("resolve(%q, %q) = %q, want %q", test.base, test.advertised, got, test.want)
		}
	}
}

// The advertised endpoint comes from the MCP server, so it is untrusted. A
// compromised server must not be able to steer the Control Plane elsewhere.
func TestResolveMCPMessageEndpointRejectsForeignOrigin(t *testing.T) {
	for _, advertised := range []string{
		"http://169.254.169.254/latest/meta-data",
		"https://evil.example.net/messages",
		"https://mcp.example.test:9999/messages",
		"http://mcp.example.test/messages",
	} {
		if got, err := resolveMCPMessageEndpoint("https://mcp.example.test/sse", advertised); err == nil {
			t.Errorf("resolve accepted %q as %q", advertised, got)
		}
	}
}

// sseMCPServer serves the HTTP+SSE transport: an endpoint event, then the
// JSON-RPC reply for whatever is posted to the advertised message URL.
func sseMCPServer(t *testing.T, reply func(requestID string) string) *httptest.Server {
	t.Helper()
	messages := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sse", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		fmt.Fprint(w, "event: endpoint\ndata: /messages\n\n")
		flusher.Flush()
		select {
		case body := <-messages:
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", body)
			flusher.Flush()
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("POST /messages", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		messages <- reply(request.ID)
		w.WriteHeader(http.StatusAccepted)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestCallMCPOverSSEReturnsTheMatchingResponse(t *testing.T) {
	upstream := sseMCPServer(t, func(id string) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":{"content":[{"type":"text","text":"ok"}]}}`, id)
	})
	server := domain.MCPServer{Transport: "sse", Endpoint: upstream.URL + "/sse"}

	response, err := callMCPOverSSE(context.Background(), server, nil, "req-1", []byte(`{"id":"req-1"}`))
	if err != nil {
		t.Fatalf("callMCPOverSSE: %v", err)
	}
	if response["id"] != "req-1" {
		t.Fatalf("unexpected response: %+v", response)
	}
}

func TestCallMCPOverSSESkipsUnrelatedRequestIDs(t *testing.T) {
	upstream := sseMCPServer(t, func(string) string {
		return `{"jsonrpc":"2.0","id":"someone-else","result":{}}`
	})
	server := domain.MCPServer{Transport: "sse", Endpoint: upstream.URL + "/sse"}

	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-ctx.Done() }()
	defer cancel()

	// The stream closes after its single unrelated reply, so the call reports
	// that it was never answered rather than returning another call's result.
	if _, err := callMCPOverSSE(ctx, server, nil, "req-1", []byte(`{"id":"req-1"}`)); err == nil {
		t.Fatal("expected an error when the response id never matches")
	}
}

func TestCallMCPOverSSERejectsNonSuccessStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(upstream.Close)
	server := domain.MCPServer{Transport: "sse", Endpoint: upstream.URL}

	_, err := callMCPOverSSE(context.Background(), server, nil, "req-1", []byte(`{}`))
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected a 401 to surface, got %v", err)
	}
}

func TestCallMCPSendsTheDecryptedCredential(t *testing.T) {
	var seen string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":"req-1","result":{}}`)
	}))
	t.Cleanup(upstream.Close)
	server := domain.MCPServer{Transport: "streamable-http", Endpoint: upstream.URL}

	if _, err := callMCPOverHTTP(context.Background(), server, []byte("mcp-token"), []byte(`{}`)); err != nil {
		t.Fatalf("callMCPOverHTTP: %v", err)
	}
	if seen != "Bearer mcp-token" {
		t.Fatalf("Authorization = %q", seen)
	}
}

func TestCallMCPOmitsAuthorizationWithoutASecret(t *testing.T) {
	var present bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, present = r.Header["Authorization"]
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":"req-1","result":{}}`)
	}))
	t.Cleanup(upstream.Close)
	server := domain.MCPServer{Transport: "streamable-http", Endpoint: upstream.URL}

	if _, err := callMCPOverHTTP(context.Background(), server, nil, []byte(`{}`)); err != nil {
		t.Fatalf("callMCPOverHTTP: %v", err)
	}
	if present {
		t.Fatal("Authorization header was sent without a registered secret")
	}
}
