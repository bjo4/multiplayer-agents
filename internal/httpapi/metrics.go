package httpapi

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/metrics"
)

// streamBuckets measure connections that are meant to stay open — the Agent
// websocket and the console's event stream. Their lifetime says something about
// Session length rather than about latency, so they get their own scale.
var streamBuckets = []float64{1, 10, 60, 300, 900, 1800, 3600, 7200, 21600}

// serverMetrics is the Control Plane's whole instrumentation surface. Keeping
// the definitions in one place makes the label sets reviewable: every label
// value below is drawn from a fixed set, never from tenant data.
type serverMetrics struct {
	requests    *metrics.CounterVec
	duration    *metrics.HistogramVec
	inFlight    *metrics.GaugeVec
	streams     *metrics.GaugeVec
	streamTime  *metrics.HistogramVec
	sessions    *metrics.CounterVec
	sessionTime *metrics.HistogramVec
	jobs        *metrics.CounterVec
	egress      *metrics.CounterVec
	gateway     *metrics.CounterVec
	gatewayTime *metrics.HistogramVec
	tokens      *metrics.CounterVec
	mcpCalls    *metrics.CounterVec
	mcpTime     *metrics.HistogramVec
	mcpWait     *metrics.HistogramVec
}

func newServerMetrics(registry *metrics.Registry) *serverMetrics {
	return &serverMetrics{
		requests: registry.Counter("http_requests_total",
			"HTTP requests handled, by matched route.", "route", "method", "status"),
		duration: registry.Histogram("http_request_duration_seconds",
			"How long HTTP requests took, excluding long-lived streams.", nil, "route", "method"),
		inFlight: registry.Gauge("http_requests_in_flight",
			"HTTP requests currently being handled."),
		streams: registry.Gauge("http_streams_active",
			"Long-lived connections currently open.", "route"),
		streamTime: registry.Histogram("http_stream_duration_seconds",
			"How long long-lived connections stayed open.", streamBuckets, "route"),

		sessions: registry.Counter("agent_session_transitions_total",
			"Session state transitions the Control Plane recorded.", "state"),
		sessionTime: registry.Histogram("agent_session_duration_seconds",
			"How long Sessions ran before reaching a terminal state.", streamBuckets, "state"),
		jobs: registry.Counter("agent_runtime_jobs_total",
			"Runtime jobs handed to a Worker.", "kind"),
		egress: registry.Counter("agent_egress_requests_total",
			"Agent egress requests seen by the policy proxy.", "decision", "method"),

		gateway: registry.Counter("model_gateway_requests_total",
			"Model completions proxied for Agents.", "result"),
		gatewayTime: registry.Histogram("model_gateway_duration_seconds",
			"How long the upstream model provider took.", nil),
		tokens: registry.Counter("model_gateway_tokens_total",
			"Tokens reported by the upstream model provider.", "kind"),

		mcpCalls: registry.Counter("mcp_tool_calls_total",
			"MCP tools/call requests executed for Agents.", "transport", "result"),
		mcpTime: registry.Histogram("mcp_tool_call_duration_seconds",
			"How long MCP tools/call requests took.", nil, "transport"),
		mcpWait: registry.Histogram("mcp_stdio_wait_duration_seconds",
			"How long a stdio MCP call waited for a Worker to claim and complete it.", nil),
	}
}

// Registry exposes the Control Plane's metrics for a scrape. It is deliberately
// not mounted on the API mux: the API is reachable by tenants, and the registry
// carries operational internals. cmd/control-plane serves it on its own address.
func (s *Server) Registry() *metrics.Registry { return s.registry }

// transitionSession is the only path to a Session state change in the Control
// Plane, so the transition counter cannot drift from what the store actually
// accepted. A rejected transition is not counted: it did not happen.
func (s *Server) transitionSession(
	ctx context.Context, sessionID string, version int64,
	state domain.SessionState, workerID string,
) (domain.Session, error) {
	updated, err := s.store.TransitionSession(ctx, sessionID, version, state, workerID)
	if err != nil {
		return updated, err
	}
	s.metrics.sessions.With(string(updated.State)).Inc()
	// Measured from creation rather than from the start of execution, because
	// time spent queued is time the user waited too.
	if updated.State.Terminal() && !updated.CreatedAt.IsZero() {
		s.metrics.sessionTime.With(string(updated.State)).
			Observe(time.Since(updated.CreatedAt).Seconds())
	}
	return updated, nil
}

// jobKind separates a fresh dispatch from a Session adopted after a Worker
// restart. A deployment where the second is not rare has a runtime problem the
// first count would hide.
func jobKind(recovered bool) string {
	if recovered {
		return "recovered"
	}
	return "claimed"
}

// instrument records every request the API mux is asked to handle. The route
// label is the mux pattern rather than the path, so an identifier in a URL
// cannot turn into a new series.
func (s *Server) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := s.routeLabel(r)
		recorder := &recordingWriter{ResponseWriter: w, status: http.StatusOK}
		started := time.Now()
		s.metrics.inFlight.With().Inc()
		defer func() {
			elapsed := time.Since(started).Seconds()
			s.metrics.inFlight.With().Dec()
			s.metrics.requests.With(route, r.Method, strconv.Itoa(recorder.status)).Inc()
			// A websocket or event stream stays open for the length of a Session.
			// Mixing that into the request histogram would bury every real
			// latency signal underneath it.
			if recorder.streamed {
				s.metrics.streams.With(route).Dec()
				s.metrics.streamTime.With(route).Observe(elapsed)
				return
			}
			s.metrics.duration.With(route, r.Method).Observe(elapsed)
		}()
		recorder.onStream = func() { s.metrics.streams.With(route).Inc() }
		next.ServeHTTP(recorder, r)
	})
}

// routeLabel resolves the pattern the mux would match without serving the
// request. Anything unmatched collapses into one series, so a scanner probing
// random paths cannot grow the exporter.
func (s *Server) routeLabel(r *http.Request) string {
	_, pattern := s.mux.Handler(r)
	if pattern == "" {
		return "other"
	}
	// Patterns are registered as "METHOD /path"; the method is already a label.
	if _, path, found := strings.Cut(pattern, " "); found {
		return path
	}
	return pattern
}

// recordingWriter remembers the status code and whether the response turned
// into a stream. It forwards Flush and Hijack explicitly because handlers here
// assert on those interfaces directly, and a wrapper that dropped them would
// silently disable server-sent events and the Agent websocket.
type recordingWriter struct {
	http.ResponseWriter
	status   int
	written  bool
	streamed bool
	onStream func()
}

func (w *recordingWriter) WriteHeader(status int) {
	if !w.written {
		w.status = status
		w.written = true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *recordingWriter) Write(data []byte) (int, error) {
	w.written = true
	return w.ResponseWriter.Write(data)
}

func (w *recordingWriter) Flush() {
	w.markStream()
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *recordingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("httpapi: the underlying writer cannot be hijacked")
	}
	w.markStream()
	// A hijacked connection writes its own status line, so record the upgrade
	// rather than leaving the request counted as a plain 200.
	if !w.written {
		w.status = http.StatusSwitchingProtocols
		w.written = true
	}
	return hijacker.Hijack()
}

func (w *recordingWriter) markStream() {
	if w.streamed {
		return
	}
	w.streamed = true
	if w.onStream != nil {
		w.onStream()
	}
}

// Unwrap lets http.ResponseController reach the original writer for anything
// this type does not implement, such as deadlines.
func (w *recordingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
