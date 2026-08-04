package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/store"
	"github.com/bjo4/multiplayer-agents/internal/tracing"
	"github.com/google/uuid"
)

func (s *Server) requireOrgAdmin(w http.ResponseWriter, r *http.Request, organizationID string) bool {
	role, ok := s.requireOrgRole(w, r, organizationID, true)
	if !ok {
		return false
	}
	if role != domain.RoleOwner && role != domain.RoleAdmin {
		writeError(w, http.StatusForbidden, "forbidden", "Organization owner or administrator access is required.")
		return false
	}
	return true
}

func (s *Server) createSecret(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	if !s.requireOrgAdmin(w, r, orgID) {
		return
	}
	var input struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Value       string `json:"value"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" || input.Value == "" {
		writeError(w, http.StatusBadRequest, "invalid_secret", "Secret name and value are required.")
		return
	}
	now := time.Now().UTC()
	item := domain.Secret{
		ID: uuid.NewString(), OrganizationID: orgID, Name: input.Name,
		Description: strings.TrimSpace(input.Description), CreatedBy: currentUser(r).ID,
		CreatedAt: now, UpdatedAt: now,
	}
	ciphertext, err := s.secrets.Encrypt([]byte(input.Value), orgID+":"+item.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "secret_failed", "Could not encrypt the secret.")
		return
	}
	item.Ciphertext = ciphertext
	if err := s.store.CreateSecret(r.Context(), item); err != nil {
		writeError(w, statusForError(err), "secret_failed", err.Error())
		return
	}
	item.Ciphertext = nil
	_ = s.store.RecordAudit(r.Context(), orgID, currentUser(r).ID, "secret.created", "secret:"+item.ID, nil)
	writeJSON(w, http.StatusCreated, item)
}

func (s *Server) listSecrets(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	if _, ok := s.requireOrgRole(w, r, orgID, false); !ok {
		return
	}
	items, err := s.store.ListSecrets(r.Context(), orgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	writeList(w, items)
}

func (s *Server) createModelProvider(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	if !s.requireOrgAdmin(w, r, orgID) {
		return
	}
	var input struct {
		Name     string `json:"name"`
		BaseURL  string `json:"baseUrl"`
		SecretID string `json:"secretId"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	parsed, err := url.Parse(strings.TrimRight(input.BaseURL, "/"))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.User != nil {
		writeError(w, http.StatusBadRequest, "invalid_provider", "Provider baseUrl must be an HTTP(S) URL without embedded credentials.")
		return
	}
	secret, err := s.store.Secret(r.Context(), input.SecretID)
	if err != nil || secret.OrganizationID != orgID {
		writeError(w, http.StatusBadRequest, "invalid_provider", "The selected secret does not belong to this organization.")
		return
	}
	now := time.Now().UTC()
	item := domain.ModelProvider{
		ID: uuid.NewString(), OrganizationID: orgID, Name: strings.TrimSpace(input.Name),
		BaseURL: strings.TrimRight(parsed.String(), "/"), SecretID: input.SecretID,
		CreatedBy: currentUser(r).ID, CreatedAt: now, UpdatedAt: now,
	}
	if item.Name == "" {
		writeError(w, http.StatusBadRequest, "invalid_provider", "Provider name is required.")
		return
	}
	if err := s.store.CreateModelProvider(r.Context(), item); err != nil {
		writeError(w, statusForError(err), "provider_failed", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), orgID, currentUser(r).ID, "model_provider.created", "model_provider:"+item.ID, nil)
	writeJSON(w, http.StatusCreated, item)
}

func (s *Server) listModelProviders(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	if _, ok := s.requireOrgRole(w, r, orgID, false); !ok {
		return
	}
	items, err := s.store.ListModelProviders(r.Context(), orgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	writeList(w, items)
}

func (s *Server) providerModels(w http.ResponseWriter, r *http.Request) {
	provider, err := s.store.ModelProvider(r.Context(), r.PathValue("providerID"))
	if err != nil {
		writeError(w, statusForError(err), "provider_not_found", "Model provider was not found.")
		return
	}
	if _, ok := s.requireOrgRole(w, r, provider.OrganizationID, false); !ok {
		return
	}
	secret, err := s.store.Secret(r.Context(), provider.SecretID)
	if err != nil || secret.OrganizationID != provider.OrganizationID {
		writeError(w, http.StatusBadGateway, "provider_unavailable", "The provider credential is unavailable.")
		return
	}
	apiKey, err := s.secrets.Decrypt(secret.Ciphertext, secret.OrganizationID+":"+secret.ID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "provider_unavailable", "The provider credential could not be decrypted.")
		return
	}
	defer zeroBytes(apiKey)
	upstream, err := http.NewRequestWithContext(r.Context(), http.MethodGet, provider.BaseURL+"/models", nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, "provider_unavailable", "Could not create the provider request.")
		return
	}
	upstream.Header.Set("Authorization", "Bearer "+string(apiKey))
	upstream.Header.Set("Accept", "application/json")
	_, finish := s.startClientSpan(r.Context(), "model.catalog", upstream)
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(upstream)
	finish(response, err)
	if err != nil {
		writeError(w, http.StatusBadGateway, "provider_error", "The provider model catalog request failed.")
		return
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		writeError(w, http.StatusBadGateway, "provider_error",
			fmt.Sprintf("The provider returned status %d for /models.", response.StatusCode))
		return
	}
	var catalog struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(&catalog); err != nil {
		writeError(w, http.StatusBadGateway, "provider_error", "The provider returned an invalid model catalog.")
		return
	}
	writeList(w, catalog.Data)
}

func (s *Server) sessionModels(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authorizedSession(w, r, false)
	if !ok {
		return
	}
	agent, err := s.store.AgentVersion(r.Context(), session.AgentVersionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "agent_not_found", "Agent version was not found.")
		return
	}
	overrides, err := s.store.SessionModels(r.Context(), session.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	byBinding := make(map[string]domain.SessionModelSelection, len(overrides))
	for _, item := range overrides {
		byBinding[item.BindingName] = item
	}
	items := make([]map[string]any, 0, len(agent.Manifest.Models))
	for _, binding := range agent.Manifest.Models {
		providerID, model := binding.ProviderRef, binding.Model
		selection, overridden := byBinding[binding.Name]
		if overridden {
			providerID, model = selection.ProviderID, selection.Model
		}
		provider, _ := s.store.ModelProvider(r.Context(), providerID)
		items = append(items, map[string]any{
			"bindingName": binding.Name, "providerId": providerID, "providerName": provider.Name,
			"model": model, "overridden": overridden, "defaultProviderId": binding.ProviderRef,
			"defaultModel": binding.Model, "updatedAt": selection.UpdatedAt,
		})
	}
	writeList(w, items)
}

func (s *Server) switchSessionModel(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authorizedSession(w, r, true)
	if !ok {
		return
	}
	if session.State.Terminal() {
		writeError(w, http.StatusConflict, "session_terminal", "A completed session cannot switch models.")
		return
	}
	bindingName := r.PathValue("binding")
	agent, err := s.store.AgentVersion(r.Context(), session.AgentVersionID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "agent_not_found", "Agent version was not found.")
		return
	}
	found := false
	for _, binding := range agent.Manifest.Models {
		if binding.Name == bindingName && binding.Mode == "gateway" {
			found = true
			break
		}
	}
	if !found {
		writeError(w, http.StatusBadRequest, "invalid_binding", "The Agent has no gateway model binding with this name.")
		return
	}
	var input struct {
		ProviderID string `json:"providerId"`
		Model      string `json:"model"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	input.Model = strings.TrimSpace(input.Model)
	provider, err := s.store.ModelProvider(r.Context(), input.ProviderID)
	if err != nil || provider.OrganizationID != session.OrganizationID || input.Model == "" {
		writeError(w, http.StatusBadRequest, "invalid_selection", "A model and provider from this organization are required.")
		return
	}
	selection := domain.SessionModelSelection{
		SessionID: session.ID, BindingName: bindingName, ProviderID: provider.ID,
		Model: input.Model, UpdatedBy: currentUser(r).ID, UpdatedAt: time.Now().UTC(),
	}
	if err := s.store.SetSessionModel(r.Context(), selection); err != nil {
		writeError(w, statusForError(err), "model_switch_failed", err.Error())
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"binding": bindingName, "providerId": provider.ID,
		"providerName": provider.Name, "model": input.Model,
	})
	event, err := s.appendEvent(r.Context(), session.ID, "model.selection.changed",
		domain.EventActor{Type: "user", ID: currentUser(r).ID}, payload, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "model_switch_failed", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), session.OrganizationID, currentUser(r).ID,
		"session.model.switched", "session:"+session.ID, payload)
	writeJSON(w, http.StatusOK, map[string]any{"selection": selection, "event": event})
}

func (s *Server) createMCPServer(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	if !s.requireOrgAdmin(w, r, orgID) {
		return
	}
	var input struct {
		Name        string          `json:"name"`
		Transport   string          `json:"transport"`
		Endpoint    string          `json:"endpoint"`
		Command     []string        `json:"command"`
		Environment json.RawMessage `json:"environment"`
		SecretID    string          `json:"secretId"`
		Image       string          `json:"image"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if input.Transport != "streamable-http" && input.Transport != "sse" && input.Transport != "stdio" {
		writeError(w, http.StatusBadRequest, "invalid_mcp_server", "Transport must be streamable-http, sse, or stdio.")
		return
	}
	if input.SecretID != "" {
		secret, err := s.store.Secret(r.Context(), input.SecretID)
		if err != nil || secret.OrganizationID != orgID {
			writeError(w, http.StatusBadRequest, "invalid_mcp_server", "The selected secret does not belong to this organization.")
			return
		}
	}
	if strings.TrimSpace(input.Name) == "" ||
		(input.Transport == "stdio" && len(input.Command) == 0) ||
		(input.Transport != "stdio" && strings.TrimSpace(input.Endpoint) == "") {
		writeError(w, http.StatusBadRequest, "invalid_mcp_server", "Name and transport endpoint or command are required.")
		return
	}
	// A stdio command has to run somewhere. The runtime worker executes it in
	// this image; the Control Plane never spawns a process itself.
	if input.Transport == "stdio" && strings.TrimSpace(input.Image) == "" {
		writeError(w, http.StatusBadRequest, "invalid_mcp_server", "A stdio MCP server requires the container image its command runs in.")
		return
	}
	if len(input.Environment) == 0 {
		input.Environment = json.RawMessage(`{}`)
	}
	if input.Command == nil {
		input.Command = []string{}
	}
	item := domain.MCPServer{
		ID: uuid.NewString(), OrganizationID: orgID, Name: strings.TrimSpace(input.Name),
		Transport: input.Transport, Endpoint: strings.TrimSpace(input.Endpoint),
		Command: input.Command, Environment: input.Environment, SecretID: input.SecretID,
		Image:     strings.TrimSpace(input.Image),
		CreatedBy: currentUser(r).ID, CreatedAt: time.Now().UTC(),
	}
	if err := s.store.CreateMCPServer(r.Context(), item); err != nil {
		writeError(w, statusForError(err), "mcp_server_failed", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), orgID, currentUser(r).ID, "mcp_server.created", "mcp_server:"+item.ID, nil)
	writeJSON(w, http.StatusCreated, item)
}

func (s *Server) listMCPServers(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	if _, ok := s.requireOrgRole(w, r, orgID, false); !ok {
		return
	}
	items, err := s.store.ListMCPServers(r.Context(), orgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	writeList(w, items)
}

func (s *Server) createSkill(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	if !s.requireOrgAdmin(w, r, orgID) {
		return
	}
	var input struct {
		Name        string          `json:"name"`
		Version     string          `json:"version"`
		Description string          `json:"description"`
		Content     json.RawMessage `json:"content"`
	}
	if !decodeJSON(w, r, &input, s.config.MaxRequestBytes) {
		return
	}
	if strings.TrimSpace(input.Name) == "" || strings.TrimSpace(input.Version) == "" || len(input.Content) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_skill", "Skill name, version, and JSON content are required.")
		return
	}
	sum := sha256.Sum256(input.Content)
	item := domain.Skill{
		ID: uuid.NewString(), OrganizationID: orgID, Name: strings.TrimSpace(input.Name),
		Version: strings.TrimSpace(input.Version), Description: strings.TrimSpace(input.Description),
		Content: input.Content, Digest: hex.EncodeToString(sum[:]),
		CreatedBy: currentUser(r).ID, CreatedAt: time.Now().UTC(),
	}
	if err := s.store.CreateSkill(r.Context(), item); err != nil {
		writeError(w, statusForError(err), "skill_failed", err.Error())
		return
	}
	_ = s.store.RecordAudit(r.Context(), orgID, currentUser(r).ID, "skill.created", "skill:"+item.ID, nil)
	writeJSON(w, http.StatusCreated, item)
}

func (s *Server) listSkills(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("organizationID")
	if _, ok := s.requireOrgRole(w, r, orgID, false); !ok {
		return
	}
	items, err := s.store.ListSkills(r.Context(), orgID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	writeList(w, items)
}

func (s *Server) agentModelCompletion(w http.ResponseWriter, r *http.Request) {
	session, ok := s.authenticateAgentRequest(w, r)
	if !ok {
		return
	}
	agent, err := s.store.AgentVersion(r.Context(), session.AgentVersionID)
	if err != nil {
		writeError(w, http.StatusNotFound, "agent_not_found", "Agent version was not found.")
		return
	}
	bindingName := r.PathValue("binding")
	var binding *domain.ModelBinding
	for index := range agent.Manifest.Models {
		candidate := &agent.Manifest.Models[index]
		if candidate.Name == bindingName && candidate.Mode == "gateway" {
			binding = candidate
			break
		}
	}
	if binding == nil {
		writeError(w, http.StatusForbidden, "model_not_allowed", "This model binding is not allowed for the session.")
		return
	}
	providerID, model := binding.ProviderRef, binding.Model
	selection, selectionErr := s.store.SessionModel(r.Context(), session.ID, bindingName)
	if selectionErr == nil {
		providerID, model = selection.ProviderID, selection.Model
	} else if !errors.Is(selectionErr, store.ErrNotFound) {
		writeError(w, http.StatusBadGateway, "provider_unavailable", "The session model selection is unavailable.")
		return
	}
	provider, err := s.store.ModelProvider(r.Context(), providerID)
	if err != nil || provider.OrganizationID != session.OrganizationID {
		writeError(w, http.StatusBadGateway, "provider_unavailable", "The configured model provider is unavailable.")
		return
	}
	secret, err := s.store.Secret(r.Context(), provider.SecretID)
	if err != nil || secret.OrganizationID != session.OrganizationID {
		writeError(w, http.StatusBadGateway, "provider_unavailable", "The provider credential is unavailable.")
		return
	}
	apiKey, err := s.secrets.Decrypt(secret.Ciphertext, secret.OrganizationID+":"+secret.ID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "provider_unavailable", "The provider credential could not be decrypted.")
		return
	}
	defer func() {
		for index := range apiKey {
			apiKey[index] = 0
		}
	}()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.config.MaxRequestBytes))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Model request is too large.")
		return
	}
	var requestBody map[string]any
	if err := json.Unmarshal(body, &requestBody); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "Model request must be a JSON object.")
		return
	}
	requestBody["model"] = model
	body, _ = json.Marshal(requestBody)
	upstream, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
		provider.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusBadGateway, "provider_unavailable", "Could not create the provider request.")
		return
	}
	upstream.Header.Set("Authorization", "Bearer "+string(apiKey))
	upstream.Header.Set("Content-Type", "application/json")
	upstream.Header.Set("Accept", r.Header.Get("Accept"))
	// The model call is usually the longest thing in a Session trace, so it is
	// worth a span of its own. The provider identity is not an attribute: it is
	// tenant data, and a trace backend indexes attributes the same way a metric
	// indexes labels.
	span, finish := s.startClientSpan(r.Context(), "model.completion", upstream,
		append(sessionAttributes(session.ID, session.OrganizationID),
			tracing.String("agent_platform.model.binding", bindingName))...)
	started := time.Now()
	response, err := (&http.Client{Timeout: 10 * time.Minute}).Do(upstream)
	finish(response, err)
	if err != nil {
		s.metrics.gateway.With("unreachable").Inc()
		s.metrics.gatewayTime.With().Observe(time.Since(started).Seconds())
		writeError(w, http.StatusBadGateway, "provider_error", "The model provider request failed.")
		_, _ = s.appendEvent(r.Context(), session.ID, "model.failed", domain.EventActor{Type: "system"},
			json.RawMessage(fmt.Sprintf(`{"binding":%q,"message":"provider request failed"}`, bindingName)), "")
		return
	}
	defer response.Body.Close()
	contentType := response.Header.Get("Content-Type")
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("X-Agent-Platform-Model", model)
	// A streamed completion is forwarded untouched: buffering it to read a usage
	// block would hold back the first token, which is the whole point of asking
	// for a stream. Its tokens therefore go uncounted, and the result label says
	// so rather than leaving the counter quietly short.
	result := "ok"
	switch {
	case response.StatusCode >= 400:
		result = "provider_error"
	case strings.Contains(contentType, "text/event-stream"):
		result = "streamed"
	}
	if result == "ok" {
		body, rest := bufferForUsage(response.Body)
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, io.MultiReader(bytes.NewReader(body), rest))
		s.recordTokenUsage(body)
	} else {
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	}
	span.SetAttributes(tracing.String("agent_platform.model.result", result))
	s.metrics.gateway.With(result).Inc()
	s.metrics.gatewayTime.With().Observe(time.Since(started).Seconds())
	payload, _ := json.Marshal(map[string]any{
		"binding": bindingName, "model": model, "providerId": provider.ID,
		"statusCode": response.StatusCode, "latencyMs": time.Since(started).Milliseconds(),
	})
	_, _ = s.appendEvent(r.Context(), session.ID, "model.completed",
		domain.EventActor{Type: "system"}, payload, "")
}

// maxUsageBytes caps what a completion response may cost in memory before it is
// forwarded. A chat completion carrying a usage block is far smaller than this;
// anything larger is copied straight through and simply goes uncounted.
const maxUsageBytes = 1 << 20

// bufferForUsage reads the head of a response so its usage block can be parsed,
// and returns the remainder unread. The caller must forward both halves, in
// order, or the Agent receives a truncated completion.
func bufferForUsage(body io.Reader) ([]byte, io.Reader) {
	head, err := io.ReadAll(io.LimitReader(body, maxUsageBytes))
	if err != nil {
		return head, body
	}
	return head, body
}

// recordTokenUsage reads the usage block an OpenAI-compatible provider returns.
// A response without one is not an error: the field is optional, and the
// counter simply does not move.
func (s *Server) recordTokenUsage(body []byte) {
	// A pointer so an absent usage block is told apart from one reporting zero.
	// Adding zero would create the series and read as a completion that cost
	// nothing, which is worse than not reporting it at all.
	var payload struct {
		Usage *struct {
			PromptTokens     float64 `json:"prompt_tokens"`
			CompletionTokens float64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.Usage == nil {
		return
	}
	s.metrics.tokens.With("prompt").Add(payload.Usage.PromptTokens)
	s.metrics.tokens.With("completion").Add(payload.Usage.CompletionTokens)
}

func zeroBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
