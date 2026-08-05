package httpapi

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bjo4/multiplayer-agents/internal/broker"
	"github.com/bjo4/multiplayer-agents/internal/config"
	"github.com/bjo4/multiplayer-agents/internal/objectstore"
	"github.com/bjo4/multiplayer-agents/internal/store"
)

func metricsServer(t *testing.T) *Server {
	t.Helper()
	objects, err := objectstore.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("object store: %v", err)
	}
	server, err := New(store.NewMemory(), broker.NewMemory(), objects,
		config.Config{}, slog.New(slog.DiscardHandler), nil, nil)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	return server
}

func scrape(t *testing.T, server *Server) string {
	t.Helper()
	var buf strings.Builder
	server.Registry().Render(&buf)
	return buf.String()
}

func requireMetric(t *testing.T, output string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains(output, line) {
			t.Fatalf("expected %q in:\n%s", line, output)
		}
	}
}

func TestRequestsAreCountedByRoutePattern(t *testing.T) {
	server := metricsServer(t)
	handler := server.Handler()

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))
	// Two different Sessions must share one series, or a URL identifier would
	// become an unbounded label.
	for _, id := range []string{"session-a", "session-b"} {
		handler.ServeHTTP(httptest.NewRecorder(),
			httptest.NewRequest("GET", "/api/v1/sessions/"+id, nil))
	}

	output := scrape(t, server)
	requireMetric(t, output,
		`http_requests_total{route="/healthz",method="GET",status="200"} 1`,
		`http_requests_total{route="/api/v1/sessions/{sessionID}",method="GET",status="401"} 2`,
		`http_request_duration_seconds_count{route="/healthz",method="GET"} 1`,
	)
	if strings.Contains(output, "session-a") || strings.Contains(output, "session-b") {
		t.Fatalf("a session identifier reached a label:\n%s", output)
	}
}

// An unrouted path must not create a series, or anything scanning the API would
// grow the exporter one probe at a time.
func TestUnmatchedRoutesCollapseIntoOneSeries(t *testing.T) {
	server := metricsServer(t)
	handler := server.Handler()

	for _, path := range []string{"/nope", "/also-nope", "/wp-admin"} {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
	}

	output := scrape(t, server)
	requireMetric(t, output, `http_requests_total{route="other",method="GET",status="404"} 3`)
	if strings.Contains(output, "wp-admin") {
		t.Fatalf("an unrouted path reached a label:\n%s", output)
	}
}

func TestInFlightReturnsToZero(t *testing.T) {
	server := metricsServer(t)
	server.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))
	requireMetric(t, scrape(t, server), "http_requests_in_flight 0")
}

// The recoverer turns a panic into a 500, and that has to be what the counter
// shows: a handler that panics is exactly what an operator needs to see.
func TestPanicsAreCountedAsServerErrors(t *testing.T) {
	server := metricsServer(t)
	server.mux.HandleFunc("GET /panic", func(http.ResponseWriter, *http.Request) {
		panic("boom")
	})

	server.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/panic", nil))

	requireMetric(t, scrape(t, server),
		`http_requests_total{route="/panic",method="GET",status="500"} 1`)
}

// Handlers assert on http.Flusher directly, so a wrapper that dropped it would
// break server-sent events. It also has to keep streams out of the request
// latency histogram, which they would otherwise dominate.
func TestStreamsAreRecordedSeparatelyAndKeepFlusher(t *testing.T) {
	server := metricsServer(t)
	server.mux.HandleFunc("GET /stream", func(w http.ResponseWriter, _ *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no flusher", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
	})

	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/stream", nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("the flusher was lost through the wrapper: %d %s", recorder.Code, recorder.Body)
	}
	output := scrape(t, server)
	requireMetric(t, output,
		`http_stream_duration_seconds_count{route="/stream"} 1`,
		`http_streams_active{route="/stream"} 0`,
		`http_requests_total{route="/stream",method="GET",status="200"} 1`,
	)
	if strings.Contains(output, `http_request_duration_seconds_count{route="/stream"`) {
		t.Fatalf("a stream was mixed into the request latency histogram:\n%s", output)
	}
}

// The Agent websocket needs the connection, so the wrapper must forward Hijack
// rather than only satisfying the plain writer interface.
func TestHijackIsForwardedAndCountedAsAnUpgrade(t *testing.T) {
	server := metricsServer(t)
	hijacked := make(chan struct{})
	server.mux.HandleFunc("GET /upgrade", func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// Closing without writing a status line is what an upgrade handler does
		// when it gives up; it also stops the client below from blocking.
		conn.Close()
		close(hijacked)
	})

	listener := httptest.NewServer(server.Handler())
	defer listener.Close()
	response, err := listener.Client().Get(listener.URL + "/upgrade")
	if err == nil {
		response.Body.Close()
	}
	<-hijacked

	requireMetric(t, scrape(t, server),
		`http_requests_total{route="/upgrade",method="GET",status="101"} 1`,
		`http_streams_active{route="/upgrade"} 0`,
	)
}

// Buffering the head of a completion to read its usage block must never cost
// the Agent part of its answer. This is the one way the gateway change could
// corrupt a response, so it is tested at both sides of the cap.
func TestBufferForUsageForwardsTheWholeBody(t *testing.T) {
	for _, size := range []int{16, maxUsageBytes - 1, maxUsageBytes, maxUsageBytes + 4096} {
		original := bytes.Repeat([]byte("x"), size)
		head, rest := bufferForUsage(bytes.NewReader(original))
		forwarded, err := io.ReadAll(io.MultiReader(bytes.NewReader(head), rest))
		if err != nil {
			t.Fatalf("size %d: read: %v", size, err)
		}
		if !bytes.Equal(forwarded, original) {
			t.Fatalf("size %d: forwarded %d bytes, expected %d", size, len(forwarded), size)
		}
	}
}

func TestTokenUsageIsCounted(t *testing.T) {
	server := metricsServer(t)
	server.recordTokenUsage([]byte(`{"usage":{"prompt_tokens":120,"completion_tokens":45}}`))
	server.recordTokenUsage([]byte(`{"usage":{"prompt_tokens":30,"completion_tokens":5}}`))
	requireMetric(t, scrape(t, server),
		`model_gateway_tokens_total{kind="prompt"} 150`,
		`model_gateway_tokens_total{kind="completion"} 50`)
}

// A provider that omits usage, or answers with something that is not JSON at
// all, must leave the counter alone rather than record a zero that reads as a
// free completion.
func TestMissingOrInvalidUsageIsNotCounted(t *testing.T) {
	server := metricsServer(t)
	server.recordTokenUsage([]byte(`{"choices":[]}`))
	server.recordTokenUsage([]byte(`not json`))
	if output := scrape(t, server); strings.Contains(output, "model_gateway_tokens_total{") {
		t.Fatalf("a response without usage moved the token counter:\n%s", output)
	}
}

// The registry is operational detail and the API is reachable by tenants, so
// the two must not share a listener.
func TestMetricsAreNotMountedOnTheAPI(t *testing.T) {
	server := metricsServer(t)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("expected /metrics to be absent from the API, got %d", recorder.Code)
	}
}
