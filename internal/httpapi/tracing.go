package httpapi

import (
	"context"
	"net/http"
	"strconv"

	"github.com/bjo4/multiplayer-agents/internal/tracing"
)

// traced wraps the mux in a server span. It sits inside instrument so the two
// agree on what a request is, and it reuses the same route label: a span name
// built from the path would make every Session its own operation in the trace
// backend, which is the cardinality problem again in a different tool.
func (s *Server) traced(next http.Handler) http.Handler {
	if s.tracer == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := s.routeLabel(r)
		ctx := tracing.Extract(r.Context(), r.Header)
		ctx, span := s.tracer.Start(ctx, r.Method+" "+route, tracing.KindServer,
			tracing.String("http.request.method", r.Method),
			tracing.String("http.route", route),
		)
		defer span.End()

		recorder, ok := w.(*recordingWriter)
		if !ok {
			recorder = &recordingWriter{ResponseWriter: w, status: http.StatusOK}
			w = recorder
		}
		next.ServeHTTP(w, r.WithContext(ctx))

		span.SetAttributes(tracing.Int("http.response.status_code", int64(recorder.status)))
		// A 4xx is the caller's problem and a normal outcome for the server; a
		// 5xx is this process failing. Only the second colours the trace red.
		if recorder.status >= 500 {
			span.Fail(http.StatusText(recorder.status))
		}
	})
}

// sessionSpan names the attributes that make a trace searchable by the things
// an operator actually knows: which Session, which Agent, which organization.
func sessionAttributes(sessionID, organizationID string) []tracing.Attr {
	return []tracing.Attr{
		tracing.String("agent_platform.session.id", sessionID),
		tracing.String("agent_platform.organization.id", organizationID),
	}
}

// startClientSpan is the shape every outbound call takes: a span, the
// traceparent injected onto the request, and the status recorded on return.
func (s *Server) startClientSpan(
	ctx context.Context, name string, request *http.Request, attrs ...tracing.Attr,
) (*tracing.Span, func(*http.Response, error)) {
	ctx, span := s.tracer.Start(ctx, name, tracing.KindClient, attrs...)
	tracing.Inject(ctx, request.Header)
	return span, func(response *http.Response, err error) {
		if err != nil {
			span.RecordError(err)
			span.End()
			return
		}
		span.SetAttributes(tracing.Int("http.response.status_code", int64(response.StatusCode)))
		if response.StatusCode >= 400 {
			span.Fail("upstream returned " + strconv.Itoa(response.StatusCode))
		}
		span.End()
	}
}
