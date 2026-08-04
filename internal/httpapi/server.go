package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/auth"
	"github.com/bjo4/multiplayer-agents/internal/broker"
	"github.com/bjo4/multiplayer-agents/internal/config"
	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/metrics"
	"github.com/bjo4/multiplayer-agents/internal/objectstore"
	"github.com/bjo4/multiplayer-agents/internal/oidc"
	"github.com/bjo4/multiplayer-agents/internal/secretbox"
	"github.com/bjo4/multiplayer-agents/internal/store"
	"github.com/bjo4/multiplayer-agents/internal/tracing"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

type contextKey string

const userContextKey contextKey = "user"

type Server struct {
	store    store.Store
	broker   broker.Broker
	config   config.Config
	log      *slog.Logger
	mux      *http.ServeMux
	objects  objectstore.Store
	secrets  *secretbox.Box
	registry *metrics.Registry
	metrics  *serverMetrics
	// tracer is nil when no OTLP endpoint is configured; every method on it
	// tolerates that, so handlers do not test for it.
	tracer *tracing.Tracer
	// oidc is nil when single sign-on is not configured.
	oidc *oidc.Provider
}

// New builds the API. The registry is owned by the caller so that the broker,
// which is constructed first, reports into the same scrape; passing nil creates
// a private one, which is what tests want.
func New(st store.Store, eventBroker broker.Broker, objects objectstore.Store, cfg config.Config, logger *slog.Logger, registry *metrics.Registry, tracer *tracing.Tracer) (*Server, error) {
	var secrets *secretbox.Box
	var err error
	if cfg.SecretKey == "" {
		logger.Warn("SECRET_ENCRYPTION_KEY is unset; using a development-only deterministic key")
		secrets, err = secretbox.Development()
	} else {
		secrets, err = secretbox.New(cfg.SecretKey)
	}
	if err != nil {
		return nil, err
	}
	if registry == nil {
		registry = metrics.NewRegistry()
		metrics.AddGoRuntimeCollector(registry)
	}
	server := &Server{
		store: st, broker: eventBroker, objects: objects, secrets: secrets,
		config: cfg, log: logger, mux: http.NewServeMux(),
		registry: registry, metrics: newServerMetrics(registry), tracer: tracer,
	}
	oidcConfig := oidc.Config{
		Issuer:         cfg.OIDC.Issuer,
		ClientID:       cfg.OIDC.ClientID,
		ClientSecret:   cfg.OIDC.ClientSecret,
		RedirectURL:    cfg.PublicURL + "/api/v1/auth/oidc/callback",
		Scopes:         cfg.OIDC.Scopes,
		AllowedDomains: cfg.OIDC.AllowedDomains,
		Label:          cfg.OIDC.Label,

		AllowInsecureIssuer: cfg.OIDC.AllowInsecure,
	}
	// Misconfiguration fails at startup rather than at a user's first login.
	if err := oidcConfig.Validate(); err != nil {
		return nil, err
	}
	if oidcConfig.Enabled() {
		server.oidc = oidc.NewProvider(oidcConfig, nil)
		logger.Info("single sign-on enabled", "issuer", oidcConfig.Issuer)
	}
	server.routes()
	return server, nil
}

// Handler builds the request chain. instrument sits outside recoverer so a
// handler that panics is still counted, with the 500 the recoverer writes, and
// traced sits inside instrument so both read the same response recorder.
func (s *Server) Handler() http.Handler {
	return s.egressProxy(s.withHeaders(s.instrument(s.traced(s.recoverer(s.mux)))))
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.health)
	s.mux.HandleFunc("GET /readyz", s.ready)
	s.mux.HandleFunc("POST /api/v1/bootstrap", s.bootstrap)
	s.mux.HandleFunc("POST /api/v1/auth/login", s.login)
	s.mux.HandleFunc("GET /api/v1/auth/config", s.authConfig)
	s.mux.HandleFunc("GET /api/v1/auth/oidc/start", s.oidcStart)
	s.mux.HandleFunc("GET /api/v1/auth/oidc/callback", s.oidcCallback)
	s.mux.HandleFunc("POST /api/v1/invitations/{token}/accept", s.acceptInvitation)
	s.mux.Handle("POST /api/v1/auth/logout", s.requireUser(http.HandlerFunc(s.logout)))
	s.mux.Handle("GET /api/v1/me", s.requireUser(http.HandlerFunc(s.me)))

	s.mux.Handle("GET /api/v1/organizations", s.requireUser(http.HandlerFunc(s.listOrganizations)))
	s.mux.Handle("POST /api/v1/organizations", s.requireUser(http.HandlerFunc(s.createOrganization)))
	s.mux.Handle("GET /api/v1/organizations/{organizationID}/members", s.requireUser(http.HandlerFunc(s.listOrganizationMembers)))
	s.mux.Handle("POST /api/v1/organizations/{organizationID}/invitations", s.requireUser(http.HandlerFunc(s.createInvitation)))
	s.mux.Handle("GET /api/v1/organizations/{organizationID}/audit", s.requireUser(http.HandlerFunc(s.listAudit)))
	s.mux.Handle("GET /api/v1/organizations/{organizationID}/workspaces", s.requireUser(http.HandlerFunc(s.listWorkspaces)))
	s.mux.Handle("POST /api/v1/organizations/{organizationID}/workspaces", s.requireUser(http.HandlerFunc(s.createWorkspace)))
	s.mux.Handle("GET /api/v1/organizations/{organizationID}/secrets", s.requireUser(http.HandlerFunc(s.listSecrets)))
	s.mux.Handle("POST /api/v1/organizations/{organizationID}/secrets", s.requireUser(http.HandlerFunc(s.createSecret)))
	s.mux.Handle("GET /api/v1/organizations/{organizationID}/model-providers", s.requireUser(http.HandlerFunc(s.listModelProviders)))
	s.mux.Handle("POST /api/v1/organizations/{organizationID}/model-providers", s.requireUser(http.HandlerFunc(s.createModelProvider)))
	s.mux.Handle("GET /api/v1/model-providers/{providerID}/models", s.requireUser(http.HandlerFunc(s.providerModels)))
	s.mux.Handle("GET /api/v1/organizations/{organizationID}/mcp-servers", s.requireUser(http.HandlerFunc(s.listMCPServers)))
	s.mux.Handle("POST /api/v1/organizations/{organizationID}/mcp-servers", s.requireUser(http.HandlerFunc(s.createMCPServer)))
	s.mux.Handle("GET /api/v1/organizations/{organizationID}/skills", s.requireUser(http.HandlerFunc(s.listSkills)))
	s.mux.Handle("POST /api/v1/organizations/{organizationID}/skills", s.requireUser(http.HandlerFunc(s.createSkill)))
	s.mux.Handle("GET /api/v1/organizations/{organizationID}/workspaces/{workspaceID}/agents", s.requireUser(http.HandlerFunc(s.listAgentVersions)))
	s.mux.Handle("POST /api/v1/organizations/{organizationID}/workspaces/{workspaceID}/agents", s.requireUser(http.HandlerFunc(s.createAgentVersion)))
	s.mux.Handle("GET /api/v1/organizations/{organizationID}/workspaces/{workspaceID}/sessions", s.requireUser(http.HandlerFunc(s.listSessions)))
	s.mux.Handle("POST /api/v1/organizations/{organizationID}/workspaces/{workspaceID}/sessions", s.requireUser(http.HandlerFunc(s.createSession)))

	s.mux.Handle("GET /api/v1/sessions/{sessionID}", s.requireUser(http.HandlerFunc(s.getSession)))
	s.mux.Handle("GET /api/v1/sessions/{sessionID}/events", s.requireUser(http.HandlerFunc(s.sessionEvents)))
	s.mux.Handle("POST /api/v1/sessions/{sessionID}/commands", s.requireUser(http.HandlerFunc(s.sessionCommand)))
	s.mux.Handle("POST /api/v1/sessions/{sessionID}/handoff", s.requireUser(http.HandlerFunc(s.handoff)))
	s.mux.Handle("GET /api/v1/sessions/{sessionID}/models", s.requireUser(http.HandlerFunc(s.sessionModels)))
	s.mux.Handle("POST /api/v1/sessions/{sessionID}/models/{binding}", s.requireUser(http.HandlerFunc(s.switchSessionModel)))
	s.mux.Handle("GET /api/v1/sessions/{sessionID}/artifacts", s.requireUser(http.HandlerFunc(s.listArtifacts)))
	s.mux.Handle("GET /api/v1/sessions/{sessionID}/checkpoints", s.requireUser(http.HandlerFunc(s.listCheckpoints)))
	s.mux.Handle("GET /api/v1/artifacts/{artifactID}/content", s.requireUser(http.HandlerFunc(s.downloadArtifact)))
	s.mux.Handle("GET /api/v1/checkpoints/{checkpointID}/content", s.requireUser(http.HandlerFunc(s.downloadCheckpoint)))
	s.mux.Handle("POST /api/v1/approvals/{approvalID}/resolve", s.requireUser(http.HandlerFunc(s.resolveApproval)))

	s.mux.HandleFunc("GET /agent/v1/sessions/{sessionID}/connect", s.agentConnect)
	s.mux.HandleFunc("POST /agent/v1/sessions/{sessionID}/artifacts", s.agentArtifactUpload)
	s.mux.HandleFunc("POST /agent/v1/sessions/{sessionID}/checkpoints", s.agentCheckpointUpload)
	s.mux.HandleFunc("GET /agent/v1/sessions/{sessionID}/checkpoint", s.agentCheckpointDownload)
	s.mux.HandleFunc("POST /agent/v1/sessions/{sessionID}/models/{binding}/chat/completions", s.agentModelCompletion)
	s.mux.HandleFunc("POST /agent/v1/sessions/{sessionID}/mcp/{serverID}/tools/{toolName}", s.agentMCPToolCall)

	s.mux.HandleFunc("POST /internal/v1/runtime/jobs/claim", s.workerAuth(s.claimJob))
	s.mux.HandleFunc("POST /internal/v1/runtime/jobs/recover", s.workerAuth(s.recoverJob))
	s.mux.HandleFunc("POST /internal/v1/runtime/workers/{workerID}/heartbeat", s.workerAuth(s.workerHeartbeat))
	s.mux.HandleFunc("POST /internal/v1/runtime/sessions/{sessionID}/requeue", s.workerAuth(s.runtimeRequeue))
	s.mux.HandleFunc("POST /internal/v1/runtime/sessions/{sessionID}/state", s.workerAuth(s.runtimeState))
	s.mux.HandleFunc("GET /internal/v1/runtime/sessions/{sessionID}", s.workerAuth(s.runtimeSession))
	s.mux.HandleFunc("POST /internal/v1/runtime/mcp/claim", s.workerAuth(s.claimMCPExec))
	s.mux.HandleFunc("POST /internal/v1/runtime/mcp/{execID}/result", s.workerAuth(s.completeMCPExec))
}

func (s *Server) withHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		if s.config.AllowedOrigin != "" && r.Header.Get("Origin") == s.config.AllowedOrigin {
			w.Header().Set("Access-Control-Allow-Origin", s.config.AllowedOrigin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Idempotency-Key")
			w.Header().Set("Access-Control-Allow-Methods", "GET,POST,OPTIONS")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				s.log.ErrorContext(r.Context(), "request panic",
					"panic", recovered, "path", r.URL.Path)
				writeError(w, http.StatusInternalServerError, "internal_error", "An internal error occurred.")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("agent_platform_session")
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication is required.")
			return
		}
		user, err := s.store.UserByAuthSession(r.Context(), cookie.Value)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "The session is invalid or expired.")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userContextKey, user)))
	})
}

func (s *Server) workerAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+s.config.WorkerToken {
			writeError(w, http.StatusUnauthorized, "unauthorized", "Invalid worker token.")
			return
		}
		next(w, r)
	}
}

func currentUser(r *http.Request) domain.User {
	return r.Context().Value(userContextKey).(domain.User)
}

func (s *Server) requireOrgRole(w http.ResponseWriter, r *http.Request, organizationID string, write bool) (domain.Role, bool) {
	role, err := s.store.OrganizationRole(r.Context(), organizationID, currentUser(r).ID)
	if err != nil || (write && role == domain.RoleViewer) {
		writeError(w, http.StatusForbidden, "forbidden", "The user does not have access to this organization.")
		return "", false
	}
	return role, true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any, maxBytes int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_json", "Only one JSON value is accepted.")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// writeList renders a collection response. A nil slice marshals to null, which
// every client would otherwise have to guard against, so empty collections are
// normalized to [] here rather than in each store method.
func writeList[T any](w http.ResponseWriter, items []T) {
	if items == nil {
		items = []T{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func statusForError(err error) int {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, store.ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrAlreadyBootstrapped):
		return http.StatusConflict
	default:
		return http.StatusBadRequest
	}
}

func slug(value string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	var result strings.Builder
	lastDash := false
	for _, char := range value {
		if char >= 'a' && char <= 'z' || char >= '0' && char <= '9' {
			result.WriteRune(char)
			lastDash = false
		} else if !lastDash && result.Len() > 0 {
			result.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(result.String(), "-")
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Health(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, "not_ready", "Storage is unavailable.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) bootstrap(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Email    string `json:"email"`
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if !strings.Contains(input.Email, "@") || strings.TrimSpace(input.Name) == "" {
		writeError(w, http.StatusBadRequest, "invalid_input", "A valid email and name are required.")
		return
	}
	hash, err := auth.HashPassword(input.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_password", err.Error())
		return
	}
	user := domain.User{
		ID: uuid.NewString(), Email: strings.ToLower(input.Email), Name: strings.TrimSpace(input.Name),
		InstallationAdmin: true, CreatedAt: time.Now().UTC(),
	}
	if err := s.store.Bootstrap(r.Context(), user, hash); err != nil {
		writeError(w, statusForError(err), "bootstrap_failed", err.Error())
		return
	}
	if s.setSession(w, r, user) {
		writeJSON(w, http.StatusOK, map[string]any{"user": user})
	}
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	user, err := s.store.Authenticate(r.Context(), input.Email, input.Password)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "Email or password is incorrect.")
		return
	}
	if s.setSession(w, r, user) {
		writeJSON(w, http.StatusOK, map[string]any{"user": user})
	}
}

func (s *Server) setSession(w http.ResponseWriter, r *http.Request, user domain.User) bool {
	token, err := auth.RandomToken(32)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "session_failed", "Could not create a session.")
		return false
	}
	session := domain.AuthSession{ID: token, UserID: user.ID, ExpiresAt: time.Now().Add(s.config.SessionTTL)}
	if err := s.store.CreateAuthSession(r.Context(), session); err != nil {
		writeError(w, http.StatusInternalServerError, "session_failed", "Could not create a session.")
		return false
	}
	http.SetCookie(w, &http.Cookie{
		Name: "agent_platform_session", Value: token, Path: "/", HttpOnly: true,
		Secure: s.config.CookieSecure, SameSite: http.SameSiteLaxMode,
		Expires: session.ExpiresAt,
	})
	return true
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie("agent_platform_session"); err == nil {
		_ = s.store.DeleteAuthSession(r.Context(), cookie.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: "agent_platform_session", Value: "", Path: "/", HttpOnly: true,
		Secure: s.config.CookieSecure, SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"user": currentUser(r)})
}

func (s *Server) createOrganization(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if input.Slug == "" {
		input.Slug = slug(input.Name)
	}
	if input.Name == "" || input.Slug == "" {
		writeError(w, http.StatusBadRequest, "invalid_input", "Organization name and slug are required.")
		return
	}
	user := currentUser(r)
	org := domain.Organization{ID: uuid.NewString(), Name: input.Name, Slug: input.Slug, Role: domain.RoleOwner, CreatedAt: time.Now().UTC()}
	member := domain.Membership{OrganizationID: org.ID, UserID: user.ID, Role: domain.RoleOwner}
	if err := s.store.CreateOrganization(r.Context(), org, member); err != nil {
		writeError(w, statusForError(err), "organization_failed", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), org.ID, user.ID, "organization.created", "organization:"+org.ID, nil)
	writeJSON(w, http.StatusCreated, org)
}

func (s *Server) listOrganizations(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListOrganizations(r.Context(), currentUser(r).ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	writeList(w, items)
}

func (s *Server) listOrganizationMembers(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	if _, ok := s.requireOrgRole(w, r, orgID, false); !ok {
		return
	}
	items, err := s.store.ListOrganizationMembers(r.Context(), orgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "members_failed", err.Error())
		return
	}
	writeList(w, items)
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	role, ok := s.requireOrgRole(w, r, orgID, false)
	if !ok {
		return
	}
	if role != domain.RoleOwner && role != domain.RoleAdmin {
		writeError(w, http.StatusForbidden, "forbidden", "Only organization owners and administrators can view the audit log.")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := s.store.ListAudit(r.Context(), orgID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "audit_failed", err.Error())
		return
	}
	writeList(w, items)
}

func (s *Server) createInvitation(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	role, ok := s.requireOrgRole(w, r, orgID, true)
	if !ok {
		return
	}
	if role != domain.RoleOwner && role != domain.RoleAdmin {
		writeError(w, http.StatusForbidden, "forbidden", "Only organization owners and administrators can invite members.")
		return
	}
	var input struct {
		Email string      `json:"email"`
		Role  domain.Role `json:"role"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if !strings.Contains(input.Email, "@") || (input.Role != domain.RoleAdmin && input.Role != domain.RoleMember && input.Role != domain.RoleViewer) {
		writeError(w, http.StatusBadRequest, "invalid_invitation", "A valid email and admin, member, or viewer role are required.")
		return
	}
	token, err := auth.RandomToken(32)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "invitation_failed", "Could not create an invitation.")
		return
	}
	invitation := domain.Invitation{
		ID: uuid.NewString(), OrganizationID: orgID, Email: strings.ToLower(input.Email),
		Role: input.Role, ExpiresAt: time.Now().Add(72 * time.Hour), CreatedBy: currentUser(r).ID,
	}
	if err := s.store.CreateInvitation(r.Context(), invitation, auth.TokenHash(token)); err != nil {
		writeError(w, statusForError(err), "invitation_failed", err.Error())
		return
	}
	invitation.Token = token
	_ = s.store.RecordAudit(r.Context(), orgID, currentUser(r).ID, "invitation.created", "invitation:"+invitation.ID, nil)
	writeJSON(w, http.StatusCreated, map[string]any{
		"invitation": invitation,
		"acceptUrl":  s.config.PublicURL + "/accept-invitation?token=" + token,
	})
}

func (s *Server) acceptInvitation(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Email    string `json:"email"`
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	hash, err := auth.HashPassword(input.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_password", err.Error())
		return
	}
	user := domain.User{
		ID: uuid.NewString(), Email: strings.ToLower(input.Email), Name: strings.TrimSpace(input.Name),
		CreatedAt: time.Now().UTC(),
	}
	org, err := s.store.AcceptInvitation(r.Context(), r.PathValue("token"), user, hash)
	if err != nil {
		writeError(w, statusForError(err), "invitation_failed", "The invitation is invalid, expired, or already used.")
		return
	}
	if !s.setSession(w, r, user) {
		return
	}
	_ = s.store.RecordAudit(r.Context(), org.ID, user.ID, "invitation.accepted", "user:"+user.ID, nil)
	writeJSON(w, http.StatusOK, map[string]any{"user": user, "organization": org})
}

func (s *Server) createWorkspace(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	if _, ok := s.requireOrgRole(w, r, orgID, true); !ok {
		return
	}
	var input struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if input.Slug == "" {
		input.Slug = slug(input.Name)
	}
	if input.Name == "" || input.Slug == "" {
		writeError(w, http.StatusBadRequest, "invalid_input", "Workspace name and slug are required.")
		return
	}
	workspace := domain.Workspace{ID: uuid.NewString(), OrganizationID: orgID, Name: input.Name, Slug: input.Slug, CreatedAt: time.Now().UTC()}
	if err := s.store.CreateWorkspace(r.Context(), workspace); err != nil {
		writeError(w, statusForError(err), "workspace_failed", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), orgID, currentUser(r).ID, "workspace.created", "workspace:"+workspace.ID, nil)
	writeJSON(w, http.StatusCreated, workspace)
}

func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	if _, ok := s.requireOrgRole(w, r, orgID, false); !ok {
		return
	}
	items, err := s.store.ListWorkspaces(r.Context(), orgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	writeList(w, items)
}

func (s *Server) createAgentVersion(w http.ResponseWriter, r *http.Request) {
	orgID, workspaceID := r.PathValue("organizationID"), r.PathValue("workspaceID")
	if _, ok := s.requireOrgRole(w, r, orgID, true); !ok {
		return
	}
	var input struct {
		Manifest domain.AgentManifest `json:"manifest"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if err := input.Manifest.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_manifest", err.Error())
		return
	}
	for _, binding := range input.Manifest.Models {
		if binding.Mode != "gateway" {
			continue
		}
		provider, err := s.store.ModelProvider(r.Context(), binding.ProviderRef)
		if err != nil || provider.OrganizationID != orgID {
			writeError(w, http.StatusBadRequest, "invalid_manifest", "Model binding "+binding.Name+" references an unavailable provider.")
			return
		}
	}
	for _, binding := range input.Manifest.Secrets {
		item, err := s.store.Secret(r.Context(), binding.SecretRef)
		if err != nil || item.OrganizationID != orgID {
			writeError(w, http.StatusBadRequest, "invalid_manifest", "A secret binding references an unavailable organization secret.")
			return
		}
	}
	if len(input.Manifest.MCPServers) > 0 {
		available, err := s.store.ListMCPServers(r.Context(), orgID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "agent_failed", err.Error())
			return
		}
		ids := make(map[string]bool, len(available))
		for _, item := range available {
			ids[item.ID] = true
		}
		for _, binding := range input.Manifest.MCPServers {
			if !ids[binding.ServerRef] {
				writeError(w, http.StatusBadRequest, "invalid_manifest", "An MCP binding references an unavailable server.")
				return
			}
		}
	}
	if len(input.Manifest.Skills) > 0 {
		available, err := s.store.ListSkills(r.Context(), orgID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "agent_failed", err.Error())
			return
		}
		versions := make(map[string]bool, len(available))
		for _, item := range available {
			versions[item.Name+":"+item.Version] = true
		}
		for _, binding := range input.Manifest.Skills {
			if !versions[binding.Name+":"+binding.Version] {
				writeError(w, http.StatusBadRequest, "invalid_manifest", "Skill "+binding.Name+"@"+binding.Version+" is unavailable.")
				return
			}
		}
	}
	canonical, _ := json.Marshal(input.Manifest)
	sum := sha256.Sum256(canonical)
	agent := domain.AgentVersion{
		ID: uuid.NewString(), OrganizationID: orgID, WorkspaceID: workspaceID,
		Name: input.Manifest.Metadata.Name, Version: input.Manifest.Metadata.Version,
		Manifest: input.Manifest, Digest: "sha256:" + hex.EncodeToString(sum[:]),
		CreatedBy: currentUser(r).ID, CreatedAt: time.Now().UTC(),
	}
	if err := s.store.CreateAgentVersion(r.Context(), agent); err != nil {
		writeError(w, statusForError(err), "agent_failed", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), orgID, currentUser(r).ID, "agent_version.created", "agent_version:"+agent.ID, nil)
	writeJSON(w, http.StatusCreated, agent)
}

func (s *Server) listAgentVersions(w http.ResponseWriter, r *http.Request) {
	orgID, workspaceID := r.PathValue("organizationID"), r.PathValue("workspaceID")
	if _, ok := s.requireOrgRole(w, r, orgID, false); !ok {
		return
	}
	items, err := s.store.ListAgentVersions(r.Context(), orgID, workspaceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	writeList(w, items)
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request) {
	orgID, workspaceID := r.PathValue("organizationID"), r.PathValue("workspaceID")
	if _, ok := s.requireOrgRole(w, r, orgID, true); !ok {
		return
	}
	var input struct {
		AgentVersionID  string          `json:"agentVersionId"`
		Input           json.RawMessage `json:"input"`
		ParentSessionID string          `json:"parentSessionId"`
		CheckpointID    string          `json:"checkpointId"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	agent, err := s.store.AgentVersion(r.Context(), input.AgentVersionID)
	if err != nil || agent.OrganizationID != orgID || agent.WorkspaceID != workspaceID {
		writeError(w, http.StatusBadRequest, "invalid_agent", "Agent version does not belong to this workspace.")
		return
	}
	if input.ParentSessionID != "" {
		parent, err := s.store.Session(r.Context(), input.ParentSessionID)
		if err != nil || parent.OrganizationID != orgID || parent.WorkspaceID != workspaceID {
			writeError(w, http.StatusBadRequest, "invalid_parent_session", "Parent Session does not belong to this workspace.")
			return
		}
	}
	if input.CheckpointID != "" {
		checkpoint, err := s.store.Checkpoint(r.Context(), input.CheckpointID)
		if err != nil || checkpoint.AgentVersionID != agent.ID {
			writeError(w, http.StatusBadRequest, "invalid_checkpoint", "Checkpoint does not belong to this Agent version.")
			return
		}
		source, err := s.store.Session(r.Context(), checkpoint.SessionID)
		if err != nil || source.OrganizationID != orgID || source.WorkspaceID != workspaceID {
			writeError(w, http.StatusBadRequest, "invalid_checkpoint", "Checkpoint does not belong to this workspace.")
			return
		}
		if input.ParentSessionID != "" && checkpoint.SessionID != input.ParentSessionID {
			writeError(w, http.StatusBadRequest, "invalid_checkpoint", "Checkpoint does not belong to the selected parent Session.")
			return
		}
		if input.ParentSessionID == "" {
			input.ParentSessionID = checkpoint.SessionID
		}
	}
	if len(input.Input) == 0 {
		input.Input = json.RawMessage(`{}`)
	}
	if !json.Valid(input.Input) {
		writeError(w, http.StatusBadRequest, "invalid_input", "Session input must be valid JSON.")
		return
	}
	user := currentUser(r)
	now := time.Now().UTC()
	session := domain.Session{
		ID: uuid.NewString(), OrganizationID: orgID, WorkspaceID: workspaceID,
		AgentVersionID: agent.ID, CreatedBy: user.ID, ControllerUserID: user.ID,
		State: domain.SessionQueued, Version: 1, Input: input.Input,
		ParentSessionID: input.ParentSessionID, CheckpointID: input.CheckpointID,
		CreatedAt: now, UpdatedAt: now,
		// Kept so the Worker that eventually claims this Session continues the
		// trace of the request that asked for it, across a poll that carries no
		// header of its own.
		TraceContext: tracing.Traceparent(r.Context()),
	}
	event := newEvent(session.ID, "session.created", domain.EventActor{Type: "user", ID: user.ID}, map[string]any{
		"agentVersionId": agent.ID, "input": input.Input,
		"parentSessionId": input.ParentSessionID, "checkpointId": input.CheckpointID,
	}, "")
	if err := s.store.CreateSession(r.Context(), session, event); err != nil {
		writeError(w, statusForError(err), "session_failed", err.Error())
		return
	}
	// Counted with the transitions so that queued, running, and terminal counts
	// can be read as one series and compared against each other.
	s.metrics.sessions.With(string(session.State)).Inc()
	event.Sequence = 1
	_ = s.broker.PublishEvent(r.Context(), event)
	_ = s.store.RecordAudit(r.Context(), orgID, user.ID, "session.created", "session:"+session.ID, nil)
	writeJSON(w, http.StatusCreated, session)
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	orgID, workspaceID := r.PathValue("organizationID"), r.PathValue("workspaceID")
	if _, ok := s.requireOrgRole(w, r, orgID, false); !ok {
		return
	}
	items, err := s.store.ListSessions(r.Context(), orgID, workspaceID, 100)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	writeList(w, items)
}

func (s *Server) authorizedSession(w http.ResponseWriter, r *http.Request, write bool) (domain.Session, bool) {
	session, err := s.store.Session(r.Context(), r.PathValue("sessionID"))
	if err != nil {
		writeError(w, statusForError(err), "session_not_found", "Session not found.")
		return domain.Session{}, false
	}
	if _, ok := s.requireOrgRole(w, r, session.OrganizationID, write); !ok {
		return domain.Session{}, false
	}
	return session, true
}

func (s *Server) getSession(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authorizedSession(w, r, false)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, session)
}

func (s *Server) sessionEvents(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authorizedSession(w, r, false)
	if !ok {
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("afterSequence"), 10, 64)
	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		events, err := s.store.Events(r.Context(), session.ID, after, 500)
		if err != nil {
			writeError(w, statusForError(err), "events_failed", err.Error())
			return
		}
		writeList(w, events)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "stream_unsupported", "Streaming is unavailable.")
		return
	}
	live := make(chan domain.Event, 128)
	subscription, err := s.broker.SubscribeEvents(session.ID, live)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "stream_failed", err.Error())
		return
	}
	defer subscription.Unsubscribe()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	last := after
	backlog, err := s.store.Events(r.Context(), session.ID, after, 1000)
	if err != nil {
		return
	}
	for _, event := range backlog {
		writeSSE(w, event)
		last = event.Sequence
	}
	flusher.Flush()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case event := <-live:
			if event.Sequence <= last {
				continue
			}
			writeSSE(w, event)
			last = event.Sequence
			flusher.Flush()
		case <-heartbeat.C:
			_, _ = io.WriteString(w, ": heartbeat\n\n")
			flusher.Flush()
		}
	}
}

func writeSSE(w io.Writer, event domain.Event) {
	data, _ := json.Marshal(event)
	_, _ = fmt.Fprintf(w, "id: %d\nevent: session.event\ndata: %s\n\n", event.Sequence, data)
}

func (s *Server) sessionCommand(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authorizedSession(w, r, true)
	if !ok {
		return
	}
	var input struct {
		Type            string          `json:"type"`
		ExpectedVersion int64           `json:"expectedVersion"`
		Payload         json.RawMessage `json:"payload"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if len(input.Payload) == 0 {
		input.Payload = json.RawMessage(`{}`)
	}
	var target domain.SessionState
	var eventType string
	switch input.Type {
	case "pause":
		target, eventType = domain.SessionPausing, "session.pause.requested"
	case "resume":
		target, eventType = domain.SessionRunning, "session.resume.requested"
	case "cancel":
		target, eventType = domain.SessionCancelling, "session.cancel.requested"
	case "instruction":
		eventType = "human.instruction.created"
	default:
		writeError(w, http.StatusBadRequest, "invalid_command", "Command must be pause, resume, cancel, or instruction.")
		return
	}
	if input.Type != "instruction" {
		updated, err := s.transitionSession(r.Context(), session.ID, input.ExpectedVersion, target, "")
		if err != nil {
			writeError(w, statusForError(err), "transition_failed", err.Error())
			return
		}
		session = updated
	} else if session.State.Terminal() {
		writeError(w, http.StatusConflict, "session_terminal", "A terminal session cannot receive instructions.")
		return
	}
	actor := domain.EventActor{Type: "user", ID: currentUser(r).ID}
	event, err := s.appendEvent(r.Context(), session.ID, eventType, actor, input.Payload, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "event_failed", err.Error())
		return
	}
	command := domain.SessionCommand{
		ID: uuid.NewString(), SessionID: session.ID, Type: input.Type,
		ExpectedVersion: session.Version, Payload: input.Payload, Actor: actor, CreatedAt: time.Now().UTC(),
	}
	if err := s.publishCommand(r.Context(), command); err != nil {
		writeError(w, http.StatusInternalServerError, "command_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"session": session, "event": event, "command": command})
}

func (s *Server) handoff(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authorizedSession(w, r, true)
	if !ok {
		return
	}
	user := currentUser(r)
	role, _ := s.store.OrganizationRole(r.Context(), session.OrganizationID, user.ID)
	if session.ControllerUserID != user.ID && role != domain.RoleOwner && role != domain.RoleAdmin {
		writeError(w, http.StatusForbidden, "forbidden", "Only the controller or an administrator can hand off a session.")
		return
	}
	agent, err := s.store.AgentVersion(r.Context(), session.AgentVersionID)
	if err != nil || !agent.Manifest.Collaboration.AllowHandoff {
		writeError(w, http.StatusForbidden, "handoff_disabled", "This Agent Manifest does not allow controller handoff.")
		return
	}
	var input struct {
		ControllerUserID string `json:"controllerUserId"`
		ExpectedVersion  int64  `json:"expectedVersion"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if _, err := s.store.OrganizationRole(r.Context(), session.OrganizationID, input.ControllerUserID); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_controller", "The target user is not an organization member.")
		return
	}
	updated, err := s.store.HandoffSession(r.Context(), session.ID, input.ExpectedVersion, input.ControllerUserID)
	if err != nil {
		writeError(w, statusForError(err), "handoff_failed", err.Error())
		return
	}
	payload, _ := json.Marshal(map[string]string{"from": session.ControllerUserID, "to": input.ControllerUserID})
	event, _ := s.appendEvent(r.Context(), session.ID, "session.handoff.completed",
		domain.EventActor{Type: "user", ID: user.ID}, payload, "")
	command := domain.SessionCommand{
		ID: uuid.NewString(), SessionID: session.ID, Type: "handoff", Payload: payload,
		Actor: domain.EventActor{Type: "user", ID: user.ID}, CreatedAt: time.Now().UTC(),
	}
	if err := s.publishCommand(r.Context(), command); err != nil {
		writeError(w, http.StatusInternalServerError, "command_failed", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), session.OrganizationID, user.ID,
		"session.handoff", "session:"+session.ID, payload)
	writeJSON(w, http.StatusOK, map[string]any{"session": updated, "event": event})
}

func (s *Server) resolveApproval(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Decision string `json:"decision"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if input.Decision != "approved" && input.Decision != "rejected" {
		writeError(w, http.StatusBadRequest, "invalid_decision", "Decision must be approved or rejected.")
		return
	}
	approval, err := s.store.Approval(r.Context(), r.PathValue("approvalID"))
	if err != nil {
		writeError(w, statusForError(err), "approval_not_found", "Approval not found.")
		return
	}
	session, err := s.store.Session(r.Context(), approval.SessionID)
	if err != nil {
		writeError(w, http.StatusNotFound, "session_not_found", "Session not found.")
		return
	}
	if _, ok := s.requireOrgRole(w, r, session.OrganizationID, true); !ok {
		return
	}
	approval, err = s.store.ResolveApproval(r.Context(), approval.ID, currentUser(r).ID, input.Decision)
	if err != nil {
		writeError(w, statusForError(err), "approval_conflict", "This approval has already been resolved.")
		return
	}
	if session.State == domain.SessionWaitingApproval {
		session, _ = s.transitionSession(r.Context(), session.ID, session.Version, domain.SessionRunning, "")
	}
	payload, _ := json.Marshal(map[string]string{"approvalId": approval.ID, "decision": approval.Decision})
	event, _ := s.appendEvent(r.Context(), session.ID, "approval.resolved",
		domain.EventActor{Type: "user", ID: currentUser(r).ID}, payload, "")
	command := domain.SessionCommand{
		ID: uuid.NewString(), SessionID: session.ID, Type: "approval.result", Payload: payload,
		Actor: domain.EventActor{Type: "user", ID: currentUser(r).ID}, CreatedAt: time.Now().UTC(),
	}
	if err := s.publishCommand(r.Context(), command); err != nil {
		writeError(w, http.StatusInternalServerError, "command_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approval": approval, "event": event})
}

func (s *Server) listArtifacts(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authorizedSession(w, r, false)
	if !ok {
		return
	}
	items, err := s.store.ListArtifacts(r.Context(), session.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "artifacts_failed", err.Error())
		return
	}
	writeList(w, items)
}

func (s *Server) listCheckpoints(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authorizedSession(w, r, false)
	if !ok {
		return
	}
	items, err := s.store.ListCheckpoints(r.Context(), session.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "checkpoints_failed", err.Error())
		return
	}
	writeList(w, items)
}

func (s *Server) downloadArtifact(w http.ResponseWriter, r *http.Request) {
	artifact, err := s.store.Artifact(r.Context(), r.PathValue("artifactID"))
	if err != nil {
		writeError(w, statusForError(err), "artifact_not_found", "Artifact not found.")
		return
	}
	session, err := s.store.Session(r.Context(), artifact.SessionID)
	if err != nil {
		writeError(w, http.StatusNotFound, "session_not_found", "Session not found.")
		return
	}
	if _, ok := s.requireOrgRole(w, r, session.OrganizationID, false); !ok {
		return
	}
	content, err := s.objects.Get(r.Context(), artifact.ObjectKey)
	if err != nil {
		writeError(w, http.StatusNotFound, "artifact_content_missing", "Artifact content is unavailable.")
		return
	}
	defer content.Close()
	w.Header().Set("Content-Type", artifact.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(artifact.Size, 10))
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, artifact.Name))
	w.Header().Set("Cache-Control", "private, max-age=0")
	_, _ = io.Copy(w, content)
}

// agentCheckpointDownload serves the checkpoint a Session was created from,
// authenticated by that Session's own Agent token.
//
// It exists so a runtime can stream a restored checkpoint into the workspace
// instead of carrying the bytes itself. The Kubernetes runtime used a per-
// Session Secret, which caps at 1 MB; fetching removes that ceiling.
//
// This exposes nothing new to the Agent: the same bytes are mounted into its
// workspace either way. It serves only the one checkpoint named by this
// Session, so a compromised Agent cannot walk the organization's checkpoints.
func (s *Server) agentCheckpointDownload(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authenticateAgentRequest(w, r)
	if !ok {
		return
	}
	if session.CheckpointID == "" {
		writeError(w, http.StatusNotFound, "no_checkpoint", "This Session was not created from a checkpoint.")
		return
	}
	checkpoint, err := s.store.Checkpoint(r.Context(), session.CheckpointID)
	if err != nil || checkpoint.AgentVersionID != session.AgentVersionID {
		writeError(w, http.StatusNotFound, "checkpoint_not_found", "Checkpoint not found.")
		return
	}
	content, err := s.objects.Get(r.Context(), checkpoint.ObjectKey)
	if err != nil {
		writeError(w, http.StatusNotFound, "checkpoint_content_missing", "Checkpoint content is unavailable.")
		return
	}
	defer content.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	// The runtime verifies this before handing the bytes to the Agent.
	w.Header().Set("X-Checkpoint-Sha256", checkpoint.SHA256)
	w.Header().Set("Cache-Control", "private, max-age=0")
	if _, err := io.Copy(w, io.LimitReader(content, s.config.MaxArtifactBytes)); err != nil {
		s.log.Warn("stream checkpoint to agent", "sessionId", session.ID, "error", err)
	}
}

func (s *Server) downloadCheckpoint(w http.ResponseWriter, r *http.Request) {
	checkpoint, err := s.store.Checkpoint(r.Context(), r.PathValue("checkpointID"))
	if err != nil {
		writeError(w, statusForError(err), "checkpoint_not_found", "Checkpoint not found.")
		return
	}
	session, err := s.store.Session(r.Context(), checkpoint.SessionID)
	if err != nil {
		writeError(w, http.StatusNotFound, "session_not_found", "Session not found.")
		return
	}
	if _, ok := s.requireOrgRole(w, r, session.OrganizationID, false); !ok {
		return
	}
	content, err := s.objects.Get(r.Context(), checkpoint.ObjectKey)
	if err != nil {
		writeError(w, http.StatusNotFound, "checkpoint_content_missing", "Checkpoint content is unavailable.")
		return
	}
	defer content.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, "checkpoint-"+checkpoint.ID))
	w.Header().Set("Cache-Control", "private, max-age=0")
	_, _ = io.Copy(w, content)
}

func (s *Server) authenticateAgentRequest(w http.ResponseWriter, r *http.Request) (domain.Session, bool) {
	sessionID := r.PathValue("sessionID")
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if err := s.store.ValidateAgentToken(r.Context(), sessionID, token); err != nil {
		writeError(w, http.StatusUnauthorized, "invalid_agent_token", "Agent token is invalid.")
		return domain.Session{}, false
	}
	session, err := s.store.Session(r.Context(), sessionID)
	if err != nil {
		writeError(w, http.StatusNotFound, "session_not_found", "Session not found.")
		return domain.Session{}, false
	}
	return session, true
}

func safeObjectName(value string) string {
	value = path.Base(strings.ReplaceAll(value, "\\", "/"))
	if value == "." || value == "/" || value == "" {
		return "artifact.bin"
	}
	return value
}

func (s *Server) agentArtifactUpload(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authenticateAgentRequest(w, r)
	if !ok {
		return
	}
	if r.ContentLength <= 0 || r.ContentLength > s.config.MaxArtifactBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_artifact_size", "Artifact size is missing or exceeds the configured limit.")
		return
	}
	name := safeObjectName(r.Header.Get("X-Artifact-Name"))
	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	id := uuid.NewString()
	objectKey := fmt.Sprintf("%s/%s/artifacts/%s/%s", session.OrganizationID, session.ID, id, name)
	hash := sha256.New()
	source := io.TeeReader(io.LimitReader(r.Body, s.config.MaxArtifactBytes), hash)
	if err := s.objects.Put(r.Context(), objectKey, source, r.ContentLength, contentType); err != nil {
		s.log.Error("store artifact", "error", err, "sessionId", session.ID)
		writeError(w, http.StatusInternalServerError, "artifact_store_failed", "Could not persist artifact content.")
		return
	}
	artifact := domain.Artifact{
		ID: id, SessionID: session.ID, Name: name, ContentType: contentType,
		Size: r.ContentLength, SHA256: hex.EncodeToString(hash.Sum(nil)),
		ObjectKey: objectKey, CreatedAt: time.Now().UTC(),
	}
	if err := s.store.CreateArtifact(r.Context(), artifact); err != nil {
		writeError(w, http.StatusInternalServerError, "artifact_metadata_failed", err.Error())
		return
	}
	payload, _ := json.Marshal(artifact)
	_, _ = s.appendEvent(r.Context(), session.ID, "artifact.created", domain.EventActor{Type: "agent"}, payload, "artifact:"+id)
	writeJSON(w, http.StatusCreated, artifact)
}

func (s *Server) agentCheckpointUpload(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authenticateAgentRequest(w, r)
	if !ok {
		return
	}
	if r.ContentLength <= 0 || r.ContentLength > s.config.MaxArtifactBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_checkpoint_size", "Checkpoint size is missing or exceeds the configured limit.")
		return
	}
	format := r.Header.Get("X-Checkpoint-Format")
	if format == "" {
		format = "application/octet-stream"
	}
	id := uuid.NewString()
	objectKey := fmt.Sprintf("%s/%s/checkpoints/%s", session.OrganizationID, session.ID, id)
	hash := sha256.New()
	source := io.TeeReader(io.LimitReader(r.Body, s.config.MaxArtifactBytes), hash)
	if err := s.objects.Put(r.Context(), objectKey, source, r.ContentLength, "application/octet-stream"); err != nil {
		writeError(w, http.StatusInternalServerError, "checkpoint_store_failed", "Could not persist checkpoint content.")
		return
	}
	checkpoint := domain.Checkpoint{
		ID: id, SessionID: session.ID, AgentVersionID: session.AgentVersionID,
		Format: format, ObjectKey: objectKey, SHA256: hex.EncodeToString(hash.Sum(nil)),
		CreatedAt: time.Now().UTC(),
	}
	if err := s.store.CreateCheckpoint(r.Context(), checkpoint); err != nil {
		writeError(w, http.StatusInternalServerError, "checkpoint_metadata_failed", err.Error())
		return
	}
	payload, _ := json.Marshal(checkpoint)
	_, _ = s.appendEvent(r.Context(), session.ID, "checkpoint.created", domain.EventActor{Type: "agent"}, payload, "checkpoint:"+id)
	writeJSON(w, http.StatusCreated, checkpoint)
}

func (s *Server) claimJob(w http.ResponseWriter, r *http.Request) {
	var input struct {
		WorkerID     string `json:"workerId"`
		RunnerID     string `json:"runnerId"`
		LeaseSeconds int    `json:"leaseSeconds"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if input.WorkerID == "" || input.RunnerID == "" {
		writeError(w, http.StatusBadRequest, "invalid_worker", "workerId and runnerId are required.")
		return
	}
	job, err := s.store.ClaimRuntimeJob(r.Context(), input.WorkerID, input.RunnerID, runtimeLeaseUntil(input.LeaseSeconds))
	if errors.Is(err, store.ErrNotFound) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "claim_failed", err.Error())
		return
	}
	for _, binding := range job.Agent.Manifest.Secrets {
		item, err := s.store.Secret(r.Context(), binding.SecretRef)
		if err != nil || item.OrganizationID != job.Session.OrganizationID {
			writeError(w, http.StatusInternalServerError, "claim_failed", "A runtime secret is unavailable.")
			return
		}
		value, err := s.secrets.Decrypt(item.Ciphertext, item.OrganizationID+":"+item.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "claim_failed", "A runtime secret could not be decrypted.")
			return
		}
		job.Secrets = append(job.Secrets, domain.RuntimeSecret{MountPath: binding.MountPath, Value: value})
	}
	if job.Session.CheckpointID != "" {
		checkpoint, err := s.store.Checkpoint(r.Context(), job.Session.CheckpointID)
		if err != nil || checkpoint.AgentVersionID != job.Agent.ID {
			writeError(w, http.StatusInternalServerError, "claim_failed", "The Session checkpoint is unavailable.")
			return
		}
		content, err := s.objects.Get(r.Context(), checkpoint.ObjectKey)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "claim_failed", "The Session checkpoint content is unavailable.")
			return
		}
		value, readErr := io.ReadAll(io.LimitReader(content, s.config.MaxArtifactBytes+1))
		_ = content.Close()
		if readErr != nil || int64(len(value)) > s.config.MaxArtifactBytes {
			writeError(w, http.StatusInternalServerError, "claim_failed", "The Session checkpoint content is invalid.")
			return
		}
		hash := sha256.Sum256(value)
		if hex.EncodeToString(hash[:]) != checkpoint.SHA256 {
			writeError(w, http.StatusInternalServerError, "claim_failed", "The Session checkpoint checksum is invalid.")
			return
		}
		job.Checkpoint = &domain.RuntimeCheckpoint{
			ID: checkpoint.ID, Format: checkpoint.Format, SHA256: checkpoint.SHA256, Value: value,
		}
	}
	defer func() {
		for _, secret := range job.Secrets {
			for index := range secret.Value {
				secret.Value[index] = 0
			}
		}
		if job.Checkpoint != nil {
			for index := range job.Checkpoint.Value {
				job.Checkpoint.Value[index] = 0
			}
		}
	}()
	s.metrics.jobs.With(jobKind(job.Recovered)).Inc()
	writeJSON(w, http.StatusOK, job)
}

func runtimeLeaseUntil(seconds int) time.Time {
	if seconds < 10 {
		seconds = 10
	}
	if seconds > 120 {
		seconds = 120
	}
	return time.Now().UTC().Add(time.Duration(seconds) * time.Second)
}

func (s *Server) recoverJob(w http.ResponseWriter, r *http.Request) {
	var input struct {
		WorkerID     string `json:"workerId"`
		RunnerID     string `json:"runnerId"`
		LeaseSeconds int    `json:"leaseSeconds"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if input.WorkerID == "" || input.RunnerID == "" {
		writeError(w, http.StatusBadRequest, "invalid_worker", "workerId and runnerId are required.")
		return
	}
	job, err := s.store.RecoverRuntimeJob(
		r.Context(), input.WorkerID, input.RunnerID, runtimeLeaseUntil(input.LeaseSeconds),
	)
	if errors.Is(err, store.ErrNotFound) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "recover_failed", err.Error())
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"workerId": input.WorkerID, "runnerId": input.RunnerID,
		"previousState": job.Session.State,
	})
	_, _ = s.appendEvent(r.Context(), job.Session.ID, "session.runtime.recovered",
		domain.EventActor{Type: "runtime", ID: input.WorkerID}, payload, "")
	s.metrics.jobs.With("recovered").Inc()
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) workerHeartbeat(w http.ResponseWriter, r *http.Request) {
	var input struct {
		RunnerID     string `json:"runnerId"`
		LeaseSeconds int    `json:"leaseSeconds"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	workerID := r.PathValue("workerID")
	if workerID == "" || input.RunnerID == "" {
		writeError(w, http.StatusBadRequest, "invalid_worker", "workerId and runnerId are required.")
		return
	}
	if err := s.store.RenewRuntimeLeases(
		r.Context(), workerID, input.RunnerID, runtimeLeaseUntil(input.LeaseSeconds),
	); err != nil {
		writeError(w, http.StatusInternalServerError, "heartbeat_failed", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) runtimeRequeue(w http.ResponseWriter, r *http.Request) {
	var input struct {
		WorkerID string `json:"workerId"`
		Message  string `json:"message"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	session, err := s.store.RequeueRuntimeSession(
		r.Context(), r.PathValue("sessionID"), input.WorkerID,
	)
	if err != nil {
		writeError(w, statusForError(err), "requeue_failed", err.Error())
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"state": session.State, "message": input.Message, "workerId": input.WorkerID,
	})
	event, _ := s.appendEvent(r.Context(), session.ID, "session.runtime.requeued",
		domain.EventActor{Type: "runtime", ID: input.WorkerID}, payload, "")
	writeJSON(w, http.StatusOK, map[string]any{"session": session, "event": event})
}

func (s *Server) runtimeState(w http.ResponseWriter, r *http.Request) {
	var input struct {
		State    domain.SessionState `json:"state"`
		WorkerID string              `json:"workerId"`
		Message  string              `json:"message"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	current, err := s.store.Session(r.Context(), r.PathValue("sessionID"))
	if err != nil {
		writeError(w, statusForError(err), "session_not_found", "Session not found.")
		return
	}
	if current.WorkerID != "" && current.WorkerID != input.WorkerID {
		writeError(w, http.StatusConflict, "worker_mismatch", "The session is assigned to another worker.")
		return
	}
	updated, err := s.transitionSession(r.Context(), current.ID, current.Version, input.State, input.WorkerID)
	if err != nil {
		writeError(w, statusForError(err), "transition_failed", err.Error())
		return
	}
	payload, _ := json.Marshal(map[string]any{"state": input.State, "message": input.Message, "workerId": input.WorkerID})
	event, _ := s.appendEvent(r.Context(), current.ID, "session.state.changed",
		domain.EventActor{Type: "runtime", ID: input.WorkerID}, payload, "")
	writeJSON(w, http.StatusOK, map[string]any{"session": updated, "event": event})
}

func (s *Server) runtimeSession(w http.ResponseWriter, r *http.Request) {
	session, err := s.store.Session(r.Context(), r.PathValue("sessionID"))
	if err != nil {
		writeError(w, statusForError(err), "session_not_found", "Session not found.")
		return
	}
	writeJSON(w, http.StatusOK, session)
}

type agentMessage struct {
	Kind          string          `json:"kind"`
	ClientEventID string          `json:"clientEventId,omitempty"`
	CommandID     string          `json:"commandId,omitempty"`
	Type          string          `json:"type,omitempty"`
	Payload       json.RawMessage `json:"payload,omitempty"`
	TraceID       string          `json:"traceId,omitempty"`
}

func (s *Server) agentConnect(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("sessionID")
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if err := s.store.ValidateAgentToken(r.Context(), sessionID, token); err != nil {
		writeError(w, http.StatusUnauthorized, "invalid_agent_token", "Agent token is invalid.")
		return
	}
	originPatterns := []string{}
	if s.config.AllowedOrigin != "" {
		originPatterns = append(originPatterns, s.config.AllowedOrigin)
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: originPatterns})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var writeMu sync.Mutex
	writeMessage := func(data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.Write(ctx, websocket.MessageText, data)
	}
	commands := make(chan domain.SessionCommand, 32)
	subscription, err := s.broker.SubscribeCommands(sessionID, commands)
	if err != nil {
		_ = conn.Close(websocket.StatusInternalError, "command subscription failed")
		return
	}
	defer subscription.Unsubscribe()
	pending, err := s.store.PendingSessionCommands(ctx, sessionID, 500)
	if err != nil {
		_ = conn.Close(websocket.StatusInternalError, "pending command replay failed")
		return
	}
	for _, command := range pending {
		payload, _ := json.Marshal(map[string]any{"kind": "command", "command": command})
		if err := writeMessage(payload); err != nil {
			return
		}
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case command := <-commands:
				payload, _ := json.Marshal(map[string]any{"kind": "command", "command": command})
				if err := writeMessage(payload); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var message agentMessage
		if err := json.Unmarshal(data, &message); err != nil {
			_ = writeMessage([]byte(`{"kind":"error","message":"invalid message"}`))
			continue
		}
		if message.Kind == "command_ack" && message.CommandID != "" {
			if err := s.store.AcknowledgeSessionCommand(ctx, sessionID, message.CommandID); err != nil {
				_ = writeMessage([]byte(`{"kind":"error","message":"command acknowledgement failed"}`))
			}
			continue
		}
		if message.Kind != "event" || message.Type == "" {
			_ = writeMessage([]byte(`{"kind":"error","message":"invalid message"}`))
			continue
		}
		event, err := s.handleAgentEvent(ctx, sessionID, message)
		if err != nil {
			response, _ := json.Marshal(map[string]any{"kind": "error", "clientEventId": message.ClientEventID, "message": err.Error()})
			_ = writeMessage(response)
			continue
		}
		response, _ := json.Marshal(map[string]any{"kind": "ack", "clientEventId": message.ClientEventID, "event": event})
		if err := writeMessage(response); err != nil {
			return
		}
	}
}

func (s *Server) handleAgentEvent(ctx context.Context, sessionID string, message agentMessage) (domain.Event, error) {
	if len(message.Payload) == 0 {
		message.Payload = json.RawMessage(`{}`)
	}
	event, err := s.appendEvent(ctx, sessionID, message.Type, domain.EventActor{Type: "agent"}, message.Payload, message.ClientEventID)
	if err != nil {
		return domain.Event{}, err
	}
	session, err := s.store.Session(ctx, sessionID)
	if err != nil {
		return event, nil
	}
	switch message.Type {
	case "approval.requested":
		var payload struct {
			ApprovalID string          `json:"approvalId"`
			ToolName   string          `json:"toolName"`
			Message    string          `json:"message"`
			Context    json.RawMessage `json:"context"`
		}
		if json.Unmarshal(message.Payload, &payload) == nil {
			if payload.ApprovalID == "" {
				payload.ApprovalID = uuid.NewString()
			}
			_ = s.store.CreateApproval(ctx, domain.Approval{
				ID: payload.ApprovalID, SessionID: sessionID, ToolName: payload.ToolName,
				Message: payload.Message, Status: "pending", RequestedAt: time.Now().UTC(),
				Context: payload.Context,
			})
			if session.State == domain.SessionRunning {
				_, _ = s.transitionSession(ctx, sessionID, session.Version, domain.SessionWaitingApproval, "")
			}
		}
	case "session.completed":
		if !session.State.Terminal() {
			_, _ = s.transitionSession(ctx, sessionID, session.Version, domain.SessionSucceeded, "")
		}
	case "session.failed":
		if !session.State.Terminal() {
			_, _ = s.transitionSession(ctx, sessionID, session.Version, domain.SessionFailed, "")
		}
	case "artifact.created":
		var artifact domain.Artifact
		if json.Unmarshal(message.Payload, &artifact) == nil {
			if artifact.ID == "" {
				artifact.ID = uuid.NewString()
			}
			artifact.SessionID = sessionID
			artifact.CreatedAt = time.Now().UTC()
			_ = s.store.CreateArtifact(ctx, artifact)
		}
	case "checkpoint.created":
		var checkpoint domain.Checkpoint
		if json.Unmarshal(message.Payload, &checkpoint) == nil {
			if checkpoint.ID == "" {
				checkpoint.ID = uuid.NewString()
			}
			checkpoint.SessionID = sessionID
			checkpoint.AgentVersionID = session.AgentVersionID
			checkpoint.CreatedAt = time.Now().UTC()
			_ = s.store.CreateCheckpoint(ctx, checkpoint)
		}
	}
	return event, nil
}

func newEvent(sessionID, eventType string, actor domain.EventActor, payload any, clientEventID string) domain.Event {
	data, _ := json.Marshal(payload)
	return domain.Event{
		ID: uuid.NewString(), SessionID: sessionID, SchemaVersion: "1.0",
		Type: eventType, OccurredAt: time.Now().UTC(), Actor: actor,
		Payload: data, ClientEventID: clientEventID,
	}
}

func (s *Server) appendEvent(ctx context.Context, sessionID, eventType string, actor domain.EventActor, payload json.RawMessage, clientEventID string) (domain.Event, error) {
	event := newEvent(sessionID, eventType, actor, json.RawMessage(payload), clientEventID)
	persisted, err := s.store.AppendEvent(ctx, event)
	if err != nil {
		return domain.Event{}, err
	}
	if err := s.broker.PublishEvent(ctx, persisted); err != nil {
		s.log.Warn("publish event", "error", err, "sessionId", sessionID, "sequence", persisted.Sequence)
	}
	return persisted, nil
}

func (s *Server) publishCommand(ctx context.Context, command domain.SessionCommand) error {
	if err := s.store.CreateSessionCommand(ctx, command); err != nil {
		return err
	}
	if err := s.broker.PublishCommand(ctx, command); err != nil {
		s.log.Warn("publish command; pending replay retained",
			"error", err, "sessionId", command.SessionID, "commandId", command.ID)
	}
	return nil
}
