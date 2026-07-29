package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
)

var (
	ErrNotFound            = errors.New("not found")
	ErrConflict            = errors.New("conflict")
	ErrForbidden           = errors.New("forbidden")
	ErrAlreadyBootstrapped = errors.New("installation already bootstrapped")
)

type Store interface {
	Close() error
	Health(context.Context) error

	Bootstrap(context.Context, domain.User, string) error
	Authenticate(context.Context, string, string) (domain.User, error)

	UserByFederatedIdentity(ctx context.Context, issuer, subject string) (domain.User, error)
	UserByEmail(ctx context.Context, email string) (domain.User, error)
	LinkFederatedIdentity(ctx context.Context, issuer, subject, userID string) error
	CreateFederatedUser(ctx context.Context, user domain.User, issuer, subject string) error

	CreateAuthSession(context.Context, domain.AuthSession) error
	UserByAuthSession(context.Context, string) (domain.User, error)
	DeleteAuthSession(context.Context, string) error

	CreateOrganization(context.Context, domain.Organization, domain.Membership) error
	ListOrganizations(context.Context, string) ([]domain.Organization, error)
	OrganizationRole(context.Context, string, string) (domain.Role, error)
	ListOrganizationMembers(context.Context, string) ([]domain.OrganizationMember, error)
	CreateInvitation(context.Context, domain.Invitation, string) error
	AcceptInvitation(context.Context, string, domain.User, string) (domain.Organization, error)
	CreateWorkspace(context.Context, domain.Workspace) error
	ListWorkspaces(context.Context, string) ([]domain.Workspace, error)

	SubmitMCPToolCall(context.Context, domain.MCPToolCall) error
	ClaimMCPToolCall(ctx context.Context, workerID string) (domain.MCPToolCall, error)
	CompleteMCPToolCall(ctx context.Context, id string, response []byte, callErr string) error
	AbandonMCPToolCall(ctx context.Context, id string) error
	MCPToolCall(ctx context.Context, id string) (domain.MCPToolCall, error)
	DeleteMCPToolCall(ctx context.Context, id string) error
	PurgeStaleMCPToolCalls(ctx context.Context, olderThan time.Duration) error

	CreateSecret(context.Context, domain.Secret) error
	ListSecrets(context.Context, string) ([]domain.Secret, error)
	Secret(context.Context, string) (domain.Secret, error)
	CreateModelProvider(context.Context, domain.ModelProvider) error
	ListModelProviders(context.Context, string) ([]domain.ModelProvider, error)
	ModelProvider(context.Context, string) (domain.ModelProvider, error)
	CreateMCPServer(context.Context, domain.MCPServer) error
	ListMCPServers(context.Context, string) ([]domain.MCPServer, error)
	MCPServer(context.Context, string) (domain.MCPServer, error)
	CreateSkill(context.Context, domain.Skill) error
	ListSkills(context.Context, string) ([]domain.Skill, error)

	CreateAgentVersion(context.Context, domain.AgentVersion) error
	ListAgentVersions(context.Context, string, string) ([]domain.AgentVersion, error)
	AgentVersion(context.Context, string) (domain.AgentVersion, error)

	CreateSession(context.Context, domain.Session, domain.Event) error
	Session(context.Context, string) (domain.Session, error)
	ListSessions(context.Context, string, string, int) ([]domain.Session, error)
	TransitionSession(context.Context, string, int64, domain.SessionState, string) (domain.Session, error)
	HandoffSession(context.Context, string, int64, string) (domain.Session, error)
	SetSessionModel(context.Context, domain.SessionModelSelection) error
	SessionModel(context.Context, string, string) (domain.SessionModelSelection, error)
	SessionModels(context.Context, string) ([]domain.SessionModelSelection, error)
	ClaimRuntimeJob(context.Context, string, string, time.Time) (domain.RuntimeJob, error)
	RecoverRuntimeJob(context.Context, string, string, time.Time) (domain.RuntimeJob, error)
	RenewRuntimeLeases(context.Context, string, string, time.Time) error
	RequeueRuntimeSession(context.Context, string, string) (domain.Session, error)
	ValidateAgentToken(context.Context, string, string) error

	AppendEvent(context.Context, domain.Event) (domain.Event, error)
	Events(context.Context, string, int64, int) ([]domain.Event, error)
	CreateSessionCommand(context.Context, domain.SessionCommand) error
	PendingSessionCommands(context.Context, string, int) ([]domain.SessionCommand, error)
	AcknowledgeSessionCommand(context.Context, string, string) error
	CreateApproval(context.Context, domain.Approval) error
	ResolveApproval(context.Context, string, string, string) (domain.Approval, error)
	Approval(context.Context, string) (domain.Approval, error)

	CreateArtifact(context.Context, domain.Artifact) error
	Artifact(context.Context, string) (domain.Artifact, error)
	ListArtifacts(context.Context, string) ([]domain.Artifact, error)
	CreateCheckpoint(context.Context, domain.Checkpoint) error
	Checkpoint(context.Context, string) (domain.Checkpoint, error)
	ListCheckpoints(context.Context, string) ([]domain.Checkpoint, error)

	RecordAudit(context.Context, string, string, string, string, json.RawMessage) error
	ListAudit(context.Context, string, int) ([]domain.AuditEntry, error)
}
