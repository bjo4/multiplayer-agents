package httpapi

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

var hopByHopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "TE", "Trailer", "Transfer-Encoding", "Upgrade",
}

func proxyCredentials(header string) (string, string, bool) {
	scheme, encoded, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return "", "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", "", false
	}
	sessionID, token, ok := strings.Cut(string(decoded), ":")
	return sessionID, token, ok && sessionID != "" && token != ""
}

func normalizedEgressTarget(value string) (string, string) {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" {
		return "", ""
	}
	if strings.Contains(value, "://") {
		parsed, err := url.Parse(value)
		if err != nil {
			return "", ""
		}
		return parsed.Hostname(), parsed.Port()
	}
	parsed, err := url.Parse("//" + value)
	if err != nil {
		return "", ""
	}
	return parsed.Hostname(), parsed.Port()
}

func egressAllowed(allow []string, target string) bool {
	parsed, err := url.Parse("//" + target)
	if err != nil {
		return false
	}
	host, port := strings.ToLower(parsed.Hostname()), parsed.Port()
	if host == "" {
		return false
	}
	for _, item := range allow {
		allowedHost, allowedPort := normalizedEgressTarget(item)
		if allowedHost == "" || allowedPort != "" && allowedPort != port {
			continue
		}
		if allowedHost == host {
			return true
		}
		if strings.HasPrefix(allowedHost, "*.") {
			suffix := strings.TrimPrefix(allowedHost, "*")
			if strings.HasSuffix(host, suffix) && host != strings.TrimPrefix(suffix, ".") {
				return true
			}
		}
	}
	return false
}

func removeHopByHop(header http.Header) {
	for _, name := range hopByHopHeaders {
		header.Del(name)
	}
}

func (s *Server) egressProxy(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect && !r.URL.IsAbs() {
			next.ServeHTTP(w, r)
			return
		}
		sessionID, token, ok := proxyCredentials(r.Header.Get("Proxy-Authorization"))
		if !ok || s.store.ValidateAgentToken(r.Context(), sessionID, token) != nil {
			s.metrics.egress.With("unauthenticated", r.Method).Inc()
			w.Header().Set("Proxy-Authenticate", `Basic realm="agent-platform-egress"`)
			writeError(w, http.StatusProxyAuthRequired, "proxy_auth_required", "Valid Session proxy credentials are required.")
			return
		}
		session, err := s.store.Session(r.Context(), sessionID)
		if err != nil || session.State.Terminal() {
			writeError(w, http.StatusForbidden, "session_inactive", "The Session is not active.")
			return
		}
		agent, err := s.store.AgentVersion(r.Context(), session.AgentVersionID)
		if err != nil {
			writeError(w, http.StatusForbidden, "agent_not_found", "The Agent Manifest is unavailable.")
			return
		}
		target := r.URL.Host
		if r.Method == http.MethodConnect {
			target = r.Host
		}
		if !egressAllowed(agent.Manifest.Network.EgressAllow, target) {
			// The destination is deliberately not a label: an Agent chooses it,
			// so it is exactly the kind of value that would grow without bound.
			// The denial event carries it for anyone who needs the detail.
			s.metrics.egress.With("denied", r.Method).Inc()
			s.recordEgressEvent(r.Context(), session.ID, "network.egress.denied", r.Method, target, http.StatusForbidden)
			writeError(w, http.StatusForbidden, "egress_denied", "The destination is not allowed by the Agent Manifest.")
			return
		}
		s.metrics.egress.With("allowed", r.Method).Inc()
		if r.Method == http.MethodConnect {
			s.proxyConnect(w, r, session, target)
			return
		}
		s.proxyHTTP(w, r, session, target)
	})
}

func (s *Server) proxyConnect(w http.ResponseWriter, r *http.Request, session domain.Session, target string) {
	upstream, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(r.Context(), "tcp", target)
	if err != nil {
		s.recordEgressEvent(r.Context(), session.ID, "network.egress.failed", r.Method, target, 0)
		writeError(w, http.StatusBadGateway, "egress_unavailable", "The allowed destination is unavailable.")
		return
	}
	controller := http.NewResponseController(w)
	client, readWriter, err := controller.Hijack()
	if err != nil {
		upstream.Close()
		writeError(w, http.StatusInternalServerError, "proxy_failed", "Could not establish the proxy tunnel.")
		return
	}
	_, _ = readWriter.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
	_ = readWriter.Flush()
	s.recordEgressEvent(r.Context(), session.ID, "network.egress.opened", r.Method, target, http.StatusOK)
	go func() {
		defer client.Close()
		defer upstream.Close()
		_, _ = io.Copy(upstream, client)
	}()
	go func() {
		defer client.Close()
		defer upstream.Close()
		_, _ = io.Copy(client, upstream)
	}()
}

func (s *Server) proxyHTTP(w http.ResponseWriter, r *http.Request, session domain.Session, target string) {
	if r.URL.Scheme != "http" && r.URL.Scheme != "https" {
		writeError(w, http.StatusBadRequest, "egress_scheme_invalid", "Only HTTP and HTTPS destinations are supported.")
		return
	}
	request := r.Clone(r.Context())
	request.RequestURI = ""
	removeHopByHop(request.Header)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 60 * time.Second
	defer transport.CloseIdleConnections()
	response, err := transport.RoundTrip(request)
	if err != nil {
		s.recordEgressEvent(r.Context(), session.ID, "network.egress.failed", r.Method, target, 0)
		writeError(w, http.StatusBadGateway, "egress_unavailable", "The allowed destination is unavailable.")
		return
	}
	defer response.Body.Close()
	removeHopByHop(response.Header)
	for name, values := range response.Header {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
	s.recordEgressEvent(r.Context(), session.ID, "network.egress.completed", r.Method, target, response.StatusCode)
}

func (s *Server) recordEgressEvent(ctx context.Context, sessionID, eventType, method, target string, status int) {
	payload := []byte(fmt.Sprintf(
		`{"method":%q,"target":%q,"statusCode":%d}`,
		method, target, status,
	))
	_, _ = s.appendEvent(ctx, sessionID, eventType, domain.EventActor{Type: "system"}, payload, "")
}
