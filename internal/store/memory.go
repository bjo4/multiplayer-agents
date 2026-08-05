package store

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/auth"
	"github.com/bjo4/multiplayer-agents/internal/domain"
)

type passwordRecord struct {
	User domain.User
	Hash string
}

type Memory struct {
	mu            sync.RWMutex
	users         map[string]passwordRecord
	identities    map[string]string
	authSessions  map[string]domain.AuthSession
	organizations map[string]domain.Organization
	memberships   map[string]domain.Membership
	invitations   map[string]domain.Invitation
	workspaces    map[string]domain.Workspace
	agents        map[string]domain.AgentVersion
	sessions      map[string]domain.Session
	sessionModels map[string]domain.SessionModelSelection
	agentTokens   map[string]string
	events        map[string][]domain.Event
	eventIDs      map[string]domain.Event
	commands      map[string]domain.SessionCommand
	approvals     map[string]domain.Approval
	artifacts     map[string][]domain.Artifact
	artifactByID  map[string]domain.Artifact
	checkpoints   map[string]domain.Checkpoint
	secrets       map[string]domain.Secret
	providers     map[string]domain.ModelProvider
	mcpServers    map[string]domain.MCPServer
	skills        map[string]domain.Skill
	mcpToolCalls  map[string]domain.MCPToolCall
	mcpToolOrder  []string
	audit         []domain.AuditEntry
}

func NewMemory() *Memory {
	return &Memory{
		users:         map[string]passwordRecord{},
		identities:    map[string]string{},
		authSessions:  map[string]domain.AuthSession{},
		organizations: map[string]domain.Organization{},
		memberships:   map[string]domain.Membership{},
		invitations:   map[string]domain.Invitation{},
		workspaces:    map[string]domain.Workspace{},
		agents:        map[string]domain.AgentVersion{},
		sessions:      map[string]domain.Session{},
		sessionModels: map[string]domain.SessionModelSelection{},
		agentTokens:   map[string]string{},
		events:        map[string][]domain.Event{},
		eventIDs:      map[string]domain.Event{},
		commands:      map[string]domain.SessionCommand{},
		approvals:     map[string]domain.Approval{},
		artifacts:     map[string][]domain.Artifact{},
		artifactByID:  map[string]domain.Artifact{},
		checkpoints:   map[string]domain.Checkpoint{},
		secrets:       map[string]domain.Secret{},
		providers:     map[string]domain.ModelProvider{},
		mcpServers:    map[string]domain.MCPServer{},
		skills:        map[string]domain.Skill{},
		mcpToolCalls:  map[string]domain.MCPToolCall{},
	}
}

func (m *Memory) Close() error                 { return nil }
func (m *Memory) Health(context.Context) error { return nil }

func (m *Memory) Bootstrap(_ context.Context, user domain.User, passwordHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.users) != 0 {
		return ErrAlreadyBootstrapped
	}
	m.users[strings.ToLower(user.Email)] = passwordRecord{User: user, Hash: passwordHash}
	return nil
}

func (m *Memory) Authenticate(_ context.Context, email, password string) (domain.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.users[strings.ToLower(email)]
	// An empty hash marks a federated-only account.
	if !ok || rec.Hash == "" || !auth.VerifyPassword(rec.Hash, password) {
		return domain.User{}, ErrForbidden
	}
	return rec.User, nil
}

func (m *Memory) UserByFederatedIdentity(_ context.Context, issuer, subject string) (domain.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	userID, ok := m.identities[issuer+"\x00"+subject]
	if !ok {
		return domain.User{}, ErrNotFound
	}
	for _, rec := range m.users {
		if rec.User.ID == userID {
			return rec.User, nil
		}
	}
	return domain.User{}, ErrNotFound
}

func (m *Memory) UserByEmail(_ context.Context, email string) (domain.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rec, ok := m.users[strings.ToLower(email)]
	if !ok {
		return domain.User{}, ErrNotFound
	}
	return rec.User, nil
}

func (m *Memory) LinkFederatedIdentity(_ context.Context, issuer, subject, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := issuer + "\x00" + subject
	if existing, ok := m.identities[key]; ok && existing != userID {
		return ErrConflict
	}
	for identity, owner := range m.identities {
		if owner == userID && strings.HasPrefix(identity, issuer+"\x00") && identity != key {
			return ErrConflict
		}
	}
	m.identities[key] = userID
	return nil
}

func (m *Memory) CreateFederatedUser(_ context.Context, user domain.User, issuer, subject string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	email := strings.ToLower(user.Email)
	if _, exists := m.users[email]; exists {
		return ErrConflict
	}
	user.Email = email
	m.users[email] = passwordRecord{User: user, Hash: ""}
	m.identities[issuer+"\x00"+subject] = user.ID
	return nil
}

func (m *Memory) CreateAuthSession(_ context.Context, session domain.AuthSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.authSessions[session.ID] = session
	return nil
}

func (m *Memory) UserByAuthSession(_ context.Context, id string) (domain.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	session, ok := m.authSessions[id]
	if !ok || time.Now().After(session.ExpiresAt) {
		return domain.User{}, ErrNotFound
	}
	for _, rec := range m.users {
		if rec.User.ID == session.UserID {
			return rec.User, nil
		}
	}
	return domain.User{}, ErrNotFound
}

func (m *Memory) DeleteAuthSession(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.authSessions, id)
	return nil
}

func (m *Memory) CreateOrganization(_ context.Context, org domain.Organization, member domain.Membership) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.organizations {
		if existing.Slug == org.Slug {
			return ErrConflict
		}
	}
	m.organizations[org.ID] = org
	m.memberships[org.ID+":"+member.UserID] = member
	return nil
}

func (m *Memory) ListOrganizations(_ context.Context, userID string) ([]domain.Organization, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Organization
	for _, membership := range m.memberships {
		if membership.UserID != userID {
			continue
		}
		org := m.organizations[membership.OrganizationID]
		org.Role = membership.Role
		result = append(result, org)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	return result, nil
}

func (m *Memory) OrganizationRole(_ context.Context, organizationID, userID string) (domain.Role, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	membership, ok := m.memberships[organizationID+":"+userID]
	if !ok {
		return "", ErrForbidden
	}
	return membership.Role, nil
}

func (m *Memory) ListOrganizationMembers(_ context.Context, organizationID string) ([]domain.OrganizationMember, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.OrganizationMember
	for _, membership := range m.memberships {
		if membership.OrganizationID != organizationID {
			continue
		}
		for _, record := range m.users {
			if record.User.ID == membership.UserID {
				result = append(result, domain.OrganizationMember{
					UserID: record.User.ID, Email: record.User.Email, Name: record.User.Name,
					Role: membership.Role, CreatedAt: record.User.CreatedAt,
				})
				break
			}
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Role == result[j].Role {
			return result[i].Name < result[j].Name
		}
		return result[i].Role < result[j].Role
	})
	return result, nil
}

func (m *Memory) CreateInvitation(_ context.Context, invitation domain.Invitation, tokenHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	invitation.Token = tokenHash
	m.invitations[tokenHash] = invitation
	return nil
}

func (m *Memory) AcceptInvitation(_ context.Context, token string, user domain.User, passwordHash string) (domain.Organization, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tokenHash := auth.TokenHash(token)
	invitation, ok := m.invitations[tokenHash]
	if !ok || invitation.AcceptedAt != nil || time.Now().After(invitation.ExpiresAt) {
		return domain.Organization{}, ErrNotFound
	}
	email := strings.ToLower(user.Email)
	if !strings.EqualFold(invitation.Email, email) {
		return domain.Organization{}, ErrForbidden
	}
	if _, exists := m.users[email]; exists {
		return domain.Organization{}, ErrConflict
	}
	m.users[email] = passwordRecord{User: user, Hash: passwordHash}
	m.memberships[invitation.OrganizationID+":"+user.ID] = domain.Membership{
		OrganizationID: invitation.OrganizationID, UserID: user.ID, Role: invitation.Role,
	}
	now := time.Now().UTC()
	invitation.AcceptedAt = &now
	m.invitations[tokenHash] = invitation
	return m.organizations[invitation.OrganizationID], nil
}

func (m *Memory) CreateWorkspace(_ context.Context, workspace domain.Workspace) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.workspaces {
		if existing.OrganizationID == workspace.OrganizationID && existing.Slug == workspace.Slug {
			return ErrConflict
		}
	}
	m.workspaces[workspace.ID] = workspace
	return nil
}

func (m *Memory) ListWorkspaces(_ context.Context, organizationID string) ([]domain.Workspace, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Workspace
	for _, workspace := range m.workspaces {
		if workspace.OrganizationID == organizationID {
			result = append(result, workspace)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	return result, nil
}

func (m *Memory) SubmitMCPToolCall(_ context.Context, call domain.MCPToolCall) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	call.State = "pending"
	call.CreatedAt = time.Now().UTC()
	m.mcpToolCalls[call.ID] = call
	m.mcpToolOrder = append(m.mcpToolOrder, call.ID)
	return nil
}

func (m *Memory) ClaimMCPToolCall(_ context.Context, workerID string) (domain.MCPToolCall, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for index, id := range m.mcpToolOrder {
		call, ok := m.mcpToolCalls[id]
		if !ok {
			continue
		}
		if call.WorkerID != workerID || call.State != "pending" {
			continue
		}
		call.State = "claimed"
		m.mcpToolCalls[id] = call
		m.mcpToolOrder = append(m.mcpToolOrder[:index], m.mcpToolOrder[index+1:]...)
		return call, nil
	}
	return domain.MCPToolCall{}, ErrNotFound
}

func (m *Memory) CompleteMCPToolCall(_ context.Context, id string, response []byte, callErr string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	call, ok := m.mcpToolCalls[id]
	if !ok || (call.State != "pending" && call.State != "claimed") {
		return ErrNotFound
	}
	call.State, call.Response, call.Error = "done", response, callErr
	m.mcpToolCalls[id] = call
	return nil
}

func (m *Memory) AbandonMCPToolCall(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if call, ok := m.mcpToolCalls[id]; ok && call.State == "pending" {
		call.State = "abandoned"
		m.mcpToolCalls[id] = call
	}
	return nil
}

func (m *Memory) MCPToolCall(_ context.Context, id string) (domain.MCPToolCall, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	call, ok := m.mcpToolCalls[id]
	if !ok {
		return domain.MCPToolCall{}, ErrNotFound
	}
	return call, nil
}

func (m *Memory) DeleteMCPToolCall(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.mcpToolCalls, id)
	return nil
}

func (m *Memory) PurgeStaleMCPToolCalls(_ context.Context, olderThan time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cutoff := time.Now().Add(-olderThan)
	for id, call := range m.mcpToolCalls {
		if call.CreatedAt.Before(cutoff) {
			delete(m.mcpToolCalls, id)
		}
	}
	return nil
}

func (m *Memory) CreateSecret(_ context.Context, item domain.Secret) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.secrets {
		if existing.OrganizationID == item.OrganizationID && existing.Name == item.Name {
			return ErrConflict
		}
	}
	m.secrets[item.ID] = item
	return nil
}

func (m *Memory) ListSecrets(_ context.Context, organizationID string) ([]domain.Secret, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Secret
	for _, item := range m.secrets {
		if item.OrganizationID == organizationID {
			item.Ciphertext = nil
			result = append(result, item)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	return result, nil
}

func (m *Memory) Secret(_ context.Context, id string) (domain.Secret, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	item, ok := m.secrets[id]
	if !ok {
		return domain.Secret{}, ErrNotFound
	}
	return item, nil
}

func (m *Memory) CreateModelProvider(_ context.Context, item domain.ModelProvider) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if secret, ok := m.secrets[item.SecretID]; !ok || secret.OrganizationID != item.OrganizationID {
		return ErrNotFound
	}
	for _, existing := range m.providers {
		if existing.OrganizationID == item.OrganizationID && existing.Name == item.Name {
			return ErrConflict
		}
	}
	m.providers[item.ID] = item
	return nil
}

func (m *Memory) ListModelProviders(_ context.Context, organizationID string) ([]domain.ModelProvider, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.ModelProvider
	for _, item := range m.providers {
		if item.OrganizationID == organizationID {
			result = append(result, item)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	return result, nil
}

func (m *Memory) ModelProvider(_ context.Context, id string) (domain.ModelProvider, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	item, ok := m.providers[id]
	if !ok {
		return domain.ModelProvider{}, ErrNotFound
	}
	return item, nil
}

func (m *Memory) CreateMCPServer(_ context.Context, item domain.MCPServer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.mcpServers {
		if existing.OrganizationID == item.OrganizationID && existing.Name == item.Name {
			return ErrConflict
		}
	}
	m.mcpServers[item.ID] = item
	return nil
}

func (m *Memory) ListMCPServers(_ context.Context, organizationID string) ([]domain.MCPServer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.MCPServer
	for _, item := range m.mcpServers {
		if item.OrganizationID == organizationID {
			result = append(result, item)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	return result, nil
}

func (m *Memory) MCPServer(_ context.Context, id string) (domain.MCPServer, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	item, ok := m.mcpServers[id]
	if !ok {
		return domain.MCPServer{}, ErrNotFound
	}
	return item, nil
}

func (m *Memory) CreateSkill(_ context.Context, item domain.Skill) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.skills {
		if existing.OrganizationID == item.OrganizationID && existing.Name == item.Name && existing.Version == item.Version {
			return ErrConflict
		}
	}
	m.skills[item.ID] = item
	return nil
}

func (m *Memory) ListSkills(_ context.Context, organizationID string) ([]domain.Skill, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Skill
	for _, item := range m.skills {
		if item.OrganizationID == organizationID {
			result = append(result, item)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	return result, nil
}

func (m *Memory) CreateAgentVersion(_ context.Context, agent domain.AgentVersion) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.agents {
		if existing.WorkspaceID == agent.WorkspaceID && existing.Name == agent.Name && existing.Version == agent.Version {
			return ErrConflict
		}
	}
	m.agents[agent.ID] = agent
	return nil
}

func (m *Memory) ListAgentVersions(_ context.Context, organizationID, workspaceID string) ([]domain.AgentVersion, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.AgentVersion
	for _, agent := range m.agents {
		if agent.OrganizationID == organizationID && agent.WorkspaceID == workspaceID {
			result = append(result, agent)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.After(result[j].CreatedAt) })
	return result, nil
}

func (m *Memory) AgentVersion(_ context.Context, id string) (domain.AgentVersion, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	agent, ok := m.agents[id]
	if !ok {
		return domain.AgentVersion{}, ErrNotFound
	}
	return agent, nil
}

func (m *Memory) CreateSession(_ context.Context, session domain.Session, event domain.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[session.ID] = session
	event.Sequence = 1
	m.events[session.ID] = []domain.Event{event}
	m.eventIDs[event.ID] = event
	return nil
}

func (m *Memory) Session(_ context.Context, id string) (domain.Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	session, ok := m.sessions[id]
	if !ok {
		return domain.Session{}, ErrNotFound
	}
	return session, nil
}

func (m *Memory) ListSessions(_ context.Context, organizationID, workspaceID string, limit int) ([]domain.Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Session
	for _, session := range m.sessions {
		if session.OrganizationID == organizationID && session.WorkspaceID == workspaceID {
			result = append(result, session)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.After(result[j].CreatedAt) })
	if limit > 0 && len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}

func (m *Memory) TransitionSession(_ context.Context, id string, expectedVersion int64, state domain.SessionState, workerID string) (domain.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[id]
	if !ok {
		return domain.Session{}, ErrNotFound
	}
	if expectedVersion >= 0 && session.Version != expectedVersion {
		return domain.Session{}, ErrConflict
	}
	if err := domain.ValidateTransition(session.State, state); err != nil {
		return domain.Session{}, err
	}
	session.State = state
	session.Version++
	session.UpdatedAt = time.Now().UTC()
	if workerID != "" {
		session.WorkerID = workerID
	}
	m.sessions[id] = session
	return session, nil
}

func (m *Memory) HandoffSession(_ context.Context, id string, expectedVersion int64, controllerID string) (domain.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[id]
	if !ok {
		return domain.Session{}, ErrNotFound
	}
	if session.Version != expectedVersion {
		return domain.Session{}, ErrConflict
	}
	session.ControllerUserID = controllerID
	session.Version++
	session.UpdatedAt = time.Now().UTC()
	m.sessions[id] = session
	return session, nil
}

func (m *Memory) SetSessionModel(_ context.Context, item domain.SessionModelSelection) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[item.SessionID]; !ok {
		return ErrNotFound
	}
	m.sessionModels[item.SessionID+":"+item.BindingName] = item
	return nil
}

func (m *Memory) SessionModel(_ context.Context, sessionID, bindingName string) (domain.SessionModelSelection, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	item, ok := m.sessionModels[sessionID+":"+bindingName]
	if !ok {
		return domain.SessionModelSelection{}, ErrNotFound
	}
	return item, nil
}

func (m *Memory) SessionModels(_ context.Context, sessionID string) ([]domain.SessionModelSelection, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.sessions[sessionID]; !ok {
		return nil, ErrNotFound
	}
	var result []domain.SessionModelSelection
	for _, item := range m.sessionModels {
		if item.SessionID == sessionID {
			result = append(result, item)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].BindingName < result[j].BindingName })
	return result, nil
}

func (m *Memory) ClaimRuntimeJob(_ context.Context, workerID, runnerID string, leaseUntil time.Time) (domain.RuntimeJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var selected *domain.Session
	for _, candidate := range m.sessions {
		if candidate.State == domain.SessionQueued && (selected == nil || candidate.CreatedAt.Before(selected.CreatedAt)) {
			copy := candidate
			selected = &copy
		}
	}
	if selected == nil {
		return domain.RuntimeJob{}, ErrNotFound
	}
	selected.State = domain.SessionProvisioning
	selected.WorkerID = workerID
	selected.RunnerID = runnerID
	selected.LeaseExpiresAt = &leaseUntil
	selected.Version++
	selected.UpdatedAt = time.Now().UTC()
	m.sessions[selected.ID] = *selected
	agent := m.agents[selected.AgentVersionID]
	token, err := auth.RandomToken(32)
	if err != nil {
		return domain.RuntimeJob{}, err
	}
	m.agentTokens[selected.ID] = auth.TokenHash(token)
	return domain.RuntimeJob{Session: *selected, Agent: agent, AgentToken: token,
		TraceContext: selected.TraceContext}, nil
}

func (m *Memory) RecoverRuntimeJob(_ context.Context, workerID, runnerID string, leaseUntil time.Time) (domain.RuntimeJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var selected *domain.Session
	now := time.Now()
	for _, candidate := range m.sessions {
		recoverable := !candidate.State.Terminal() && candidate.State != domain.SessionQueued
		expired := candidate.LeaseExpiresAt == nil || candidate.LeaseExpiresAt.Before(now)
		if candidate.RunnerID == runnerID && candidate.WorkerID != workerID && recoverable && expired &&
			(selected == nil || candidate.UpdatedAt.Before(selected.UpdatedAt)) {
			copy := candidate
			selected = &copy
		}
	}
	if selected == nil {
		return domain.RuntimeJob{}, ErrNotFound
	}
	selected.WorkerID = workerID
	selected.LeaseExpiresAt = &leaseUntil
	selected.Version++
	selected.UpdatedAt = time.Now().UTC()
	m.sessions[selected.ID] = *selected
	return domain.RuntimeJob{
		Session: *selected, Agent: m.agents[selected.AgentVersionID], Recovered: true,
		TraceContext: selected.TraceContext,
	}, nil
}

func (m *Memory) RenewRuntimeLeases(_ context.Context, workerID, runnerID string, leaseUntil time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, session := range m.sessions {
		if session.WorkerID == workerID && session.RunnerID == runnerID && !session.State.Terminal() {
			session.LeaseExpiresAt = &leaseUntil
			m.sessions[id] = session
		}
	}
	return nil
}

func (m *Memory) RequeueRuntimeSession(_ context.Context, sessionID, workerID string) (domain.Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	session, ok := m.sessions[sessionID]
	if !ok {
		return domain.Session{}, ErrNotFound
	}
	if session.WorkerID != workerID || session.State.Terminal() || session.State == domain.SessionQueued {
		return domain.Session{}, ErrConflict
	}
	session.State = domain.SessionQueued
	session.WorkerID = ""
	session.RunnerID = ""
	session.LeaseExpiresAt = nil
	session.Version++
	session.UpdatedAt = time.Now().UTC()
	m.sessions[sessionID] = session
	return session, nil
}

func (m *Memory) ValidateAgentToken(_ context.Context, sessionID, token string) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	stored, ok := m.agentTokens[sessionID]
	if !ok || stored != auth.TokenHash(token) {
		return ErrForbidden
	}
	return nil
}

func (m *Memory) AppendEvent(_ context.Context, event domain.Event) (domain.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if event.ClientEventID != "" {
		if existing, ok := m.eventIDs[event.SessionID+":"+event.ClientEventID]; ok {
			return existing, nil
		}
	}
	if _, ok := m.sessions[event.SessionID]; !ok {
		return domain.Event{}, ErrNotFound
	}
	event.Sequence = int64(len(m.events[event.SessionID]) + 1)
	m.events[event.SessionID] = append(m.events[event.SessionID], event)
	m.eventIDs[event.ID] = event
	if event.ClientEventID != "" {
		m.eventIDs[event.SessionID+":"+event.ClientEventID] = event
	}
	return event, nil
}

func (m *Memory) Events(_ context.Context, sessionID string, after int64, limit int) ([]domain.Event, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.sessions[sessionID]; !ok {
		return nil, ErrNotFound
	}
	var result []domain.Event
	for _, event := range m.events[sessionID] {
		if event.Sequence > after {
			result = append(result, event)
		}
		if limit > 0 && len(result) == limit {
			break
		}
	}
	return result, nil
}

func (m *Memory) CreateSessionCommand(_ context.Context, command domain.SessionCommand) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[command.SessionID]; !ok {
		return ErrNotFound
	}
	if _, exists := m.commands[command.ID]; exists {
		return ErrConflict
	}
	m.commands[command.ID] = command
	return nil
}

func (m *Memory) PendingSessionCommands(_ context.Context, sessionID string, limit int) ([]domain.SessionCommand, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.sessions[sessionID]; !ok {
		return nil, ErrNotFound
	}
	var result []domain.SessionCommand
	for _, command := range m.commands {
		if command.SessionID == sessionID && command.AcknowledgedAt == nil {
			result = append(result, command)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	if limit > 0 && len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}

func (m *Memory) AcknowledgeSessionCommand(_ context.Context, sessionID, commandID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	command, ok := m.commands[commandID]
	if !ok || command.SessionID != sessionID {
		return ErrNotFound
	}
	if command.AcknowledgedAt == nil {
		now := time.Now().UTC()
		command.AcknowledgedAt = &now
		m.commands[commandID] = command
	}
	return nil
}

func (m *Memory) CreateApproval(_ context.Context, approval domain.Approval) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.approvals[approval.ID] = approval
	return nil
}

func (m *Memory) ResolveApproval(_ context.Context, id, userID, decision string) (domain.Approval, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	approval, ok := m.approvals[id]
	if !ok {
		return domain.Approval{}, ErrNotFound
	}
	if approval.Status != "pending" {
		return domain.Approval{}, ErrConflict
	}
	now := time.Now().UTC()
	approval.Status = "resolved"
	approval.Decision = decision
	approval.ResolvedBy = userID
	approval.ResolvedAt = &now
	m.approvals[id] = approval
	return approval, nil
}

func (m *Memory) Approval(_ context.Context, id string) (domain.Approval, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	approval, ok := m.approvals[id]
	if !ok {
		return domain.Approval{}, ErrNotFound
	}
	return approval, nil
}

func (m *Memory) CreateArtifact(_ context.Context, artifact domain.Artifact) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.artifacts[artifact.SessionID] = append(m.artifacts[artifact.SessionID], artifact)
	m.artifactByID[artifact.ID] = artifact
	return nil
}

func (m *Memory) Artifact(_ context.Context, id string) (domain.Artifact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	item, ok := m.artifactByID[id]
	if !ok {
		return domain.Artifact{}, ErrNotFound
	}
	return item, nil
}

func (m *Memory) ListArtifacts(_ context.Context, sessionID string) ([]domain.Artifact, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]domain.Artifact(nil), m.artifacts[sessionID]...), nil
}

func (m *Memory) CreateCheckpoint(_ context.Context, checkpoint domain.Checkpoint) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.checkpoints[checkpoint.ID] = checkpoint
	return nil
}

func (m *Memory) Checkpoint(_ context.Context, id string) (domain.Checkpoint, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	checkpoint, ok := m.checkpoints[id]
	if !ok {
		return domain.Checkpoint{}, ErrNotFound
	}
	return checkpoint, nil
}

func (m *Memory) ListCheckpoints(_ context.Context, sessionID string) ([]domain.Checkpoint, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []domain.Checkpoint
	for _, checkpoint := range m.checkpoints {
		if checkpoint.SessionID == sessionID {
			result = append(result, checkpoint)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.After(result[j].CreatedAt) })
	return result, nil
}

func (m *Memory) RecordAudit(_ context.Context, orgID, actorID, action, target string, metadata json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	targetType, targetID := target, ""
	if parts := strings.SplitN(target, ":", 2); len(parts) == 2 {
		targetType, targetID = parts[0], parts[1]
	}
	if len(metadata) == 0 {
		metadata = json.RawMessage(`{}`)
	}
	var actorName string
	for _, record := range m.users {
		if record.User.ID == actorID {
			actorName = record.User.Name
			break
		}
	}
	m.audit = append(m.audit, domain.AuditEntry{
		ID: int64(len(m.audit) + 1), OrganizationID: orgID, ActorID: actorID,
		ActorName: actorName, Action: action, TargetType: targetType, TargetID: targetID,
		Metadata: append(json.RawMessage(nil), metadata...), OccurredAt: time.Now().UTC(),
	})
	return nil
}

func (m *Memory) ListAudit(_ context.Context, organizationID string, limit int) ([]domain.AuditEntry, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	result := make([]domain.AuditEntry, 0, limit)
	for index := len(m.audit) - 1; index >= 0 && len(result) < limit; index-- {
		if m.audit[index].OrganizationID == organizationID {
			result = append(result, m.audit[index])
		}
	}
	return result, nil
}
