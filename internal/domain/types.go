package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
)

type SessionState string

const (
	SessionQueued          SessionState = "queued"
	SessionProvisioning    SessionState = "provisioning"
	SessionRunning         SessionState = "running"
	SessionPausing         SessionState = "pausing"
	SessionPaused          SessionState = "paused"
	SessionWaitingApproval SessionState = "waiting_approval"
	SessionCancelling      SessionState = "cancelling"
	SessionSucceeded       SessionState = "succeeded"
	SessionFailed          SessionState = "failed"
	SessionCancelled       SessionState = "cancelled"
)

func (s SessionState) Terminal() bool {
	return s == SessionSucceeded || s == SessionFailed || s == SessionCancelled
}

var allowedTransitions = map[SessionState]map[SessionState]bool{
	SessionQueued: {
		SessionProvisioning: true, SessionCancelling: true, SessionCancelled: true,
	},
	SessionProvisioning: {
		SessionRunning: true, SessionCancelling: true, SessionFailed: true,
	},
	SessionRunning: {
		SessionPausing: true, SessionWaitingApproval: true, SessionCancelling: true,
		SessionSucceeded: true, SessionFailed: true,
	},
	SessionPausing: {
		SessionPaused: true, SessionRunning: true, SessionCancelling: true, SessionFailed: true,
	},
	SessionPaused: {
		SessionRunning: true, SessionCancelling: true, SessionFailed: true,
	},
	SessionWaitingApproval: {
		SessionRunning: true, SessionCancelling: true, SessionFailed: true,
	},
	SessionCancelling: {
		SessionCancelled: true, SessionFailed: true,
	},
}

func ValidateTransition(from, to SessionState) error {
	if from == to {
		return nil
	}
	if allowedTransitions[from][to] {
		return nil
	}
	return fmt.Errorf("invalid session transition %q -> %q", from, to)
}

type Role string

const (
	RoleOwner  Role = "owner"
	RoleAdmin  Role = "admin"
	RoleMember Role = "member"
	RoleViewer Role = "viewer"
)

type User struct {
	ID                string    `json:"id"`
	Email             string    `json:"email"`
	Name              string    `json:"name"`
	InstallationAdmin bool      `json:"installationAdmin"`
	CreatedAt         time.Time `json:"createdAt"`
}

type AuthSession struct {
	ID        string
	UserID    string
	ExpiresAt time.Time
}

type Organization struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Slug      string    `json:"slug"`
	Role      Role      `json:"role,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

type Membership struct {
	OrganizationID string `json:"organizationId"`
	UserID         string `json:"userId"`
	Role           Role   `json:"role"`
}

type OrganizationMember struct {
	UserID    string    `json:"userId"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	Role      Role      `json:"role"`
	CreatedAt time.Time `json:"createdAt"`
}

type Invitation struct {
	ID             string     `json:"id"`
	OrganizationID string     `json:"organizationId"`
	Email          string     `json:"email"`
	Role           Role       `json:"role"`
	Token          string     `json:"token,omitempty"`
	ExpiresAt      time.Time  `json:"expiresAt"`
	AcceptedAt     *time.Time `json:"acceptedAt,omitempty"`
	CreatedBy      string     `json:"createdBy"`
}

type Workspace struct {
	ID             string    `json:"id"`
	OrganizationID string    `json:"organizationId"`
	Name           string    `json:"name"`
	Slug           string    `json:"slug"`
	CreatedAt      time.Time `json:"createdAt"`
}

type Secret struct {
	ID             string    `json:"id"`
	OrganizationID string    `json:"organizationId"`
	Name           string    `json:"name"`
	Description    string    `json:"description,omitempty"`
	Ciphertext     []byte    `json:"-"`
	CreatedBy      string    `json:"createdBy"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

type ModelProvider struct {
	ID             string    `json:"id"`
	OrganizationID string    `json:"organizationId"`
	Name           string    `json:"name"`
	BaseURL        string    `json:"baseUrl"`
	SecretID       string    `json:"secretId"`
	CreatedBy      string    `json:"createdBy"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

type MCPServer struct {
	ID             string          `json:"id"`
	OrganizationID string          `json:"organizationId"`
	Name           string          `json:"name"`
	Transport      string          `json:"transport"`
	Endpoint       string          `json:"endpoint"`
	Command        []string        `json:"command,omitempty"`
	Environment    json.RawMessage `json:"environment,omitempty"`
	// Image is the container the stdio Command runs in. HTTP transports do not
	// use it; the Control Plane never executes a command itself.
	Image string `json:"image,omitempty"`
	// SecretID optionally names a Secret Store entry. The Control Plane
	// decrypts it and sends it as a bearer token; Agents never see the value.
	SecretID  string    `json:"secretId,omitempty"`
	CreatedBy string    `json:"createdBy"`
	CreatedAt time.Time `json:"createdAt"`
}

type Skill struct {
	ID             string          `json:"id"`
	OrganizationID string          `json:"organizationId"`
	Name           string          `json:"name"`
	Version        string          `json:"version"`
	Description    string          `json:"description,omitempty"`
	Content        json.RawMessage `json:"content"`
	Digest         string          `json:"digest"`
	CreatedBy      string          `json:"createdBy"`
	CreatedAt      time.Time       `json:"createdAt"`
}

type RuntimeResources struct {
	CPUs      float64 `json:"cpus" yaml:"cpus"`
	MemoryMB  int64   `json:"memoryMB" yaml:"memoryMB"`
	PIDsLimit int64   `json:"pidsLimit" yaml:"pidsLimit"`
}

type RuntimeSpec struct {
	Image       string           `json:"image" yaml:"image"`
	Command     []string         `json:"command,omitempty" yaml:"command,omitempty"`
	User        string           `json:"user,omitempty" yaml:"user,omitempty"`
	TimeoutSecs int64            `json:"timeoutSeconds" yaml:"timeoutSeconds"`
	Resources   RuntimeResources `json:"resources" yaml:"resources"`
}

type ModelBinding struct {
	Name        string `json:"name" yaml:"name"`
	ProviderRef string `json:"providerRef" yaml:"providerRef"`
	Model       string `json:"model" yaml:"model"`
	Mode        string `json:"mode" yaml:"mode"`
}

type ToolPolicy struct {
	Allow           []string `json:"allow,omitempty" yaml:"allow,omitempty"`
	RequireApproval []string `json:"requireApproval,omitempty" yaml:"requireApproval,omitempty"`
}

type MCPBinding struct {
	ServerRef string     `json:"serverRef" yaml:"serverRef"`
	Tools     ToolPolicy `json:"tools" yaml:"tools"`
}

type SkillBinding struct {
	Name    string `json:"name" yaml:"name"`
	Version string `json:"version" yaml:"version"`
}

type SecretBinding struct {
	SecretRef string `json:"secretRef" yaml:"secretRef"`
	MountPath string `json:"mountPath" yaml:"mountPath"`
}

type AgentManifest struct {
	APIVersion string `json:"apiVersion" yaml:"apiVersion"`
	Kind       string `json:"kind" yaml:"kind"`
	Metadata   struct {
		Name    string `json:"name" yaml:"name"`
		Version string `json:"version" yaml:"version"`
	} `json:"metadata" yaml:"metadata"`
	Runtime struct {
		RuntimeSpec `json:",inline" yaml:",inline"`
	} `json:"runtime" yaml:"runtime"`
	Models     []ModelBinding  `json:"models,omitempty" yaml:"models,omitempty"`
	MCPServers []MCPBinding    `json:"mcpServers,omitempty" yaml:"mcpServers,omitempty"`
	Skills     []SkillBinding  `json:"skills,omitempty" yaml:"skills,omitempty"`
	Secrets    []SecretBinding `json:"secrets,omitempty" yaml:"secrets,omitempty"`
	Network    struct {
		EgressAllow []string `json:"egressAllow,omitempty" yaml:"egressAllow,omitempty"`
	} `json:"network,omitempty" yaml:"network,omitempty"`
	Collaboration struct {
		AllowIntervention bool `json:"allowIntervention" yaml:"allowIntervention"`
		AllowHandoff      bool `json:"allowHandoff" yaml:"allowHandoff"`
	} `json:"collaboration" yaml:"collaboration"`
}

func (m AgentManifest) Validate() error {
	if m.APIVersion != "agent-platform.io/v1alpha1" {
		return errors.New("apiVersion must be agent-platform.io/v1alpha1")
	}
	if m.Kind != "Agent" {
		return errors.New("kind must be Agent")
	}
	if strings.TrimSpace(m.Metadata.Name) == "" || strings.TrimSpace(m.Metadata.Version) == "" {
		return errors.New("metadata.name and metadata.version are required")
	}
	if strings.TrimSpace(m.Runtime.Image) == "" {
		return errors.New("runtime.image is required")
	}
	if m.Runtime.TimeoutSecs <= 0 {
		return errors.New("runtime.timeoutSeconds must be positive")
	}
	if m.Runtime.Resources.CPUs <= 0 || m.Runtime.Resources.MemoryMB < 64 || m.Runtime.Resources.PIDsLimit <= 0 {
		return errors.New("runtime resources must define positive cpus, memoryMB >= 64, and pidsLimit")
	}
	for _, model := range m.Models {
		if model.Mode != "gateway" && model.Mode != "direct" {
			return fmt.Errorf("model binding %q mode must be gateway or direct", model.Name)
		}
	}
	for _, secret := range m.Secrets {
		cleaned := path.Clean(secret.MountPath)
		if cleaned != secret.MountPath || !strings.HasPrefix(cleaned, "/run/secrets/agent-platform/") {
			return fmt.Errorf("secret %q mountPath must be under /run/secrets/agent-platform", secret.SecretRef)
		}
	}
	return nil
}

type AgentVersion struct {
	ID             string        `json:"id"`
	OrganizationID string        `json:"organizationId"`
	WorkspaceID    string        `json:"workspaceId"`
	Name           string        `json:"name"`
	Version        string        `json:"version"`
	Manifest       AgentManifest `json:"manifest"`
	Digest         string        `json:"digest"`
	CreatedBy      string        `json:"createdBy"`
	CreatedAt      time.Time     `json:"createdAt"`
}

type Session struct {
	ID               string          `json:"id"`
	OrganizationID   string          `json:"organizationId"`
	WorkspaceID      string          `json:"workspaceId"`
	AgentVersionID   string          `json:"agentVersionId"`
	CreatedBy        string          `json:"createdBy"`
	ControllerUserID string          `json:"controllerUserId"`
	State            SessionState    `json:"state"`
	Version          int64           `json:"version"`
	Input            json.RawMessage `json:"input"`
	ParentSessionID  string          `json:"parentSessionId,omitempty"`
	CheckpointID     string          `json:"checkpointId,omitempty"`
	WorkerID         string          `json:"workerId,omitempty"`
	RunnerID         string          `json:"runnerId,omitempty"`
	LeaseExpiresAt   *time.Time      `json:"leaseExpiresAt,omitempty"`
	CreatedAt        time.Time       `json:"createdAt"`
	UpdatedAt        time.Time       `json:"updatedAt"`
	// TraceContext is the W3C traceparent of the request that created the
	// Session, kept so a Worker claiming it later can continue that trace. It is
	// never serialized with a Session: the API contract does not carry it, and a
	// Worker receives it on the RuntimeJob instead.
	TraceContext string `json:"-"`
}

// SessionModelSelection is a mutable runtime override for one immutable
// Manifest model binding. The gateway falls back to the Manifest when no
// override exists.
type SessionModelSelection struct {
	SessionID   string    `json:"sessionId"`
	BindingName string    `json:"bindingName"`
	ProviderID  string    `json:"providerId"`
	Model       string    `json:"model"`
	UpdatedBy   string    `json:"updatedBy"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type EventActor struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
}

type Event struct {
	ID            string          `json:"eventId"`
	SessionID     string          `json:"sessionId"`
	Sequence      int64           `json:"sequence"`
	SchemaVersion string          `json:"schemaVersion"`
	Type          string          `json:"type"`
	OccurredAt    time.Time       `json:"occurredAt"`
	Actor         EventActor      `json:"actor"`
	Payload       json.RawMessage `json:"payload"`
	TraceID       string          `json:"traceId,omitempty"`
	ClientEventID string          `json:"clientEventId,omitempty"`
}

type SessionCommand struct {
	ID              string          `json:"id"`
	SessionID       string          `json:"sessionId"`
	Type            string          `json:"type"`
	ExpectedVersion int64           `json:"expectedVersion"`
	Payload         json.RawMessage `json:"payload"`
	Actor           EventActor      `json:"actor"`
	CreatedAt       time.Time       `json:"createdAt"`
	AcknowledgedAt  *time.Time      `json:"acknowledgedAt,omitempty"`
}

type RuntimeJob struct {
	Session    Session            `json:"session"`
	Agent      AgentVersion       `json:"agent"`
	AgentToken string             `json:"agentToken"`
	Secrets    []RuntimeSecret    `json:"secrets,omitempty"`
	Checkpoint *RuntimeCheckpoint `json:"checkpoint,omitempty"`
	Recovered  bool               `json:"recovered,omitempty"`
	// TraceContext continues the trace of whoever created the Session across the
	// poll that handed this job over.
	TraceContext string `json:"traceContext,omitempty"`
}

type RuntimeSecret struct {
	MountPath string `json:"mountPath"`
	Value     []byte `json:"value"`
}

type RuntimeCheckpoint struct {
	ID     string `json:"id"`
	Format string `json:"format"`
	SHA256 string `json:"sha256"`
	Value  []byte `json:"value"`
}

// MCPToolCall is an authorized stdio tools/call waiting for, or answered by,
// the runtime worker that owns its Session. Request and Response hold
// secretbox ciphertext because the request carries the decrypted MCP
// credential and the Session's Agent token.
type MCPToolCall struct {
	ID             string    `json:"id"`
	OrganizationID string    `json:"organizationId"`
	SessionID      string    `json:"sessionId"`
	WorkerID       string    `json:"workerId"`
	Request        []byte    `json:"-"`
	State          string    `json:"state"`
	Response       []byte    `json:"-"`
	Error          string    `json:"error,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
}

type Approval struct {
	ID          string          `json:"id"`
	SessionID   string          `json:"sessionId"`
	ToolName    string          `json:"toolName"`
	Message     string          `json:"message"`
	Status      string          `json:"status"`
	RequestedAt time.Time       `json:"requestedAt"`
	ResolvedAt  *time.Time      `json:"resolvedAt,omitempty"`
	ResolvedBy  string          `json:"resolvedBy,omitempty"`
	Decision    string          `json:"decision,omitempty"`
	Context     json.RawMessage `json:"context,omitempty"`
}

type Artifact struct {
	ID          string    `json:"id"`
	SessionID   string    `json:"sessionId"`
	Name        string    `json:"name"`
	ContentType string    `json:"contentType"`
	Size        int64     `json:"size"`
	SHA256      string    `json:"sha256"`
	ObjectKey   string    `json:"objectKey"`
	CreatedAt   time.Time `json:"createdAt"`
}

type Checkpoint struct {
	ID             string    `json:"id"`
	SessionID      string    `json:"sessionId"`
	AgentVersionID string    `json:"agentVersionId"`
	Format         string    `json:"format"`
	ObjectKey      string    `json:"objectKey"`
	SHA256         string    `json:"sha256"`
	CreatedAt      time.Time `json:"createdAt"`
}

type AuditEntry struct {
	ID             int64           `json:"id"`
	OrganizationID string          `json:"organizationId"`
	ActorID        string          `json:"actorId"`
	ActorName      string          `json:"actorName,omitempty"`
	Action         string          `json:"action"`
	TargetType     string          `json:"targetType"`
	TargetID       string          `json:"targetId"`
	Metadata       json.RawMessage `json:"metadata"`
	OccurredAt     time.Time       `json:"occurredAt"`
}
