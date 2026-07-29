export type User = {
  id: string;
  email: string;
  name: string;
  installationAdmin: boolean;
};

export type Organization = {
  id: string;
  name: string;
  slug: string;
  role: "owner" | "admin" | "member" | "viewer";
};

export type Workspace = {
  id: string;
  organizationId: string;
  name: string;
  slug: string;
};

export type OrganizationMember = {
  userId: string;
  email: string;
  name: string;
  role: "owner" | "admin" | "member" | "viewer";
  createdAt: string;
};

export type AuditEntry = {
  id: number;
  organizationId: string;
  actorId: string;
  actorName?: string;
  action: string;
  targetType: string;
  targetId: string;
  metadata: Record<string, unknown>;
  occurredAt: string;
};

export type SecretMetadata = {
  id: string;
  organizationId: string;
  name: string;
  description?: string;
  createdAt: string;
};

export type ModelProvider = {
  id: string;
  organizationId: string;
  name: string;
  baseUrl: string;
  secretId: string;
};

export type MCPServer = {
  id: string;
  organizationId: string;
  name: string;
  transport: "streamable-http" | "sse" | "stdio";
  endpoint: string;
  command?: string[];
  /** Container the stdio command runs in; unused by the HTTP transports. */
  image?: string;
  /** Secret Store entry the control plane sends as a bearer token. */
  secretId?: string;
};

export type Skill = {
  id: string;
  organizationId: string;
  name: string;
  version: string;
  description?: string;
  digest: string;
};

export type ProviderModel = {
  id: string;
  owned_by?: string;
};

export type SessionModelSelection = {
  bindingName: string;
  providerId: string;
  providerName: string;
  model: string;
  overridden: boolean;
  defaultProviderId: string;
  defaultModel: string;
  updatedAt?: string;
};

export type AgentVersion = {
  id: string;
  name: string;
  version: string;
  digest: string;
  manifest: AgentManifest;
};

export type AgentManifest = {
  apiVersion: string;
  kind: "Agent";
  metadata: { name: string; version: string };
  runtime: {
    image: string;
    command?: string[];
    user?: string;
    timeoutSeconds: number;
    resources: { cpus: number; memoryMB: number; pidsLimit: number };
  };
  models?: Array<{
    name: string;
    providerRef: string;
    model: string;
    mode: "gateway" | "direct";
  }>;
  mcpServers?: Array<{
    serverRef: string;
    tools: { allow?: string[]; requireApproval?: string[] };
  }>;
  skills?: Array<{ name: string; version: string }>;
  secrets?: Array<{ secretRef: string; mountPath: string }>;
  network?: { egressAllow?: string[] };
  collaboration: { allowIntervention: boolean; allowHandoff: boolean };
};

export type SessionState =
  | "queued"
  | "provisioning"
  | "running"
  | "pausing"
  | "paused"
  | "waiting_approval"
  | "cancelling"
  | "succeeded"
  | "failed"
  | "cancelled";

export type Session = {
  id: string;
  organizationId: string;
  workspaceId: string;
  agentVersionId: string;
  controllerUserId: string;
  state: SessionState;
  version: number;
  input: Record<string, unknown>;
  createdAt: string;
  updatedAt: string;
};

export type SessionEvent = {
  eventId: string;
  sessionId: string;
  sequence: number;
  type: string;
  occurredAt: string;
  actor: { type: string; id?: string };
  payload: Record<string, unknown>;
};

export type Checkpoint = {
  id: string;
  sessionId: string;
  agentVersionId: string;
  format: string;
  objectKey: string;
  sha256: string;
  createdAt: string;
};

export type AuthConfig = {
  passwordLogin: boolean;
  oidcEnabled: boolean;
  oidcLabel?: string;
};

export class APIError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code?: string,
  ) {
    super(message);
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const response = await fetch(`/api/v1${path}`, {
    credentials: "include",
    ...init,
    headers: {
      ...(init?.body ? { "Content-Type": "application/json" } : {}),
      ...init?.headers,
    },
  });
  if (!response.ok) {
    let error: { error?: { code?: string; message?: string } } = {};
    try {
      error = await response.json();
    } catch {
      // Preserve the HTTP status when a proxy returns a non-JSON error.
    }
    throw new APIError(
      error.error?.message ?? `Request failed with status ${response.status}`,
      response.status,
      error.error?.code,
    );
  }
  if (response.status === 204) return undefined as T;
  return response.json() as Promise<T>;
}

export const api = {
  me: () => request<{ user: User }>("/me"),
  authConfig: () => request<AuthConfig>("/auth/config"),
  bootstrap: (input: { email: string; name: string; password: string }) =>
    request<{ user: User }>("/bootstrap", { method: "POST", body: JSON.stringify(input) }),
  login: (input: { email: string; password: string }) =>
    request<{ user: User }>("/auth/login", { method: "POST", body: JSON.stringify(input) }),
  logout: () => request<void>("/auth/logout", { method: "POST" }),
  organizations: () => request<{ items: Organization[] }>("/organizations"),
  createOrganization: (input: { name: string }) =>
    request<Organization>("/organizations", { method: "POST", body: JSON.stringify(input) }),
  workspaces: (organizationId: string) =>
    request<{ items: Workspace[] }>(`/organizations/${organizationId}/workspaces`),
  createWorkspace: (organizationId: string, input: { name: string }) =>
    request<Workspace>(`/organizations/${organizationId}/workspaces`, {
      method: "POST",
      body: JSON.stringify(input),
    }),
  organizationMembers: (organizationId: string) =>
    request<{ items: OrganizationMember[] }>(`/organizations/${organizationId}/members`),
  audit: (organizationId: string, limit = 100) =>
    request<{ items: AuditEntry[] }>(`/organizations/${organizationId}/audit?limit=${limit}`),
  secrets: (organizationId: string) =>
    request<{ items: SecretMetadata[] }>(`/organizations/${organizationId}/secrets`),
  createSecret: (
    organizationId: string,
    input: { name: string; description?: string; value: string },
  ) =>
    request<SecretMetadata>(`/organizations/${organizationId}/secrets`, {
      method: "POST",
      body: JSON.stringify(input),
    }),
  modelProviders: (organizationId: string) =>
    request<{ items: ModelProvider[] }>(`/organizations/${organizationId}/model-providers`),
  createModelProvider: (
    organizationId: string,
    input: { name: string; baseUrl: string; secretId: string },
  ) =>
    request<ModelProvider>(`/organizations/${organizationId}/model-providers`, {
      method: "POST",
      body: JSON.stringify(input),
    }),
  providerModels: (providerId: string) =>
    request<{ items: ProviderModel[] }>(`/model-providers/${providerId}/models`),
  mcpServers: (organizationId: string) =>
    request<{ items: MCPServer[] }>(`/organizations/${organizationId}/mcp-servers`),
  createMCPServer: (
    organizationId: string,
    input: {
      name: string;
      transport: "streamable-http" | "sse" | "stdio";
      endpoint: string;
      command?: string[];
      image?: string;
      secretId?: string;
    },
  ) =>
    request<MCPServer>(`/organizations/${organizationId}/mcp-servers`, {
      method: "POST",
      body: JSON.stringify({ ...input, environment: {} }),
    }),
  skills: (organizationId: string) =>
    request<{ items: Skill[] }>(`/organizations/${organizationId}/skills`),
  createSkill: (
    organizationId: string,
    input: { name: string; version: string; description?: string; content: unknown },
  ) =>
    request<Skill>(`/organizations/${organizationId}/skills`, {
      method: "POST",
      body: JSON.stringify(input),
    }),
  agents: (organizationId: string, workspaceId: string) =>
    request<{ items: AgentVersion[] }>(
      `/organizations/${organizationId}/workspaces/${workspaceId}/agents`,
    ),
  createAgent: (organizationId: string, workspaceId: string, manifest: AgentManifest) =>
    request<AgentVersion>(
      `/organizations/${organizationId}/workspaces/${workspaceId}/agents`,
      { method: "POST", body: JSON.stringify({ manifest }) },
    ),
  sessions: (organizationId: string, workspaceId: string) =>
    request<{ items: Session[] }>(
      `/organizations/${organizationId}/workspaces/${workspaceId}/sessions`,
    ),
  session: (sessionId: string) => request<Session>(`/sessions/${sessionId}`),
  checkpoints: (sessionId: string) =>
    request<{ items: Checkpoint[] }>(`/sessions/${sessionId}/checkpoints`),
  sessionModels: (sessionId: string) =>
    request<{ items: SessionModelSelection[] }>(`/sessions/${sessionId}/models`),
  switchSessionModel: (
    sessionId: string,
    binding: string,
    input: { providerId: string; model: string },
  ) =>
    request(`/sessions/${sessionId}/models/${encodeURIComponent(binding)}`, {
      method: "POST",
      body: JSON.stringify(input),
    }),
  createSession: (
    organizationId: string,
    workspaceId: string,
    input: {
      agentVersionId: string;
      input: Record<string, unknown>;
      parentSessionId?: string;
      checkpointId?: string;
    },
  ) =>
    request<Session>(
      `/organizations/${organizationId}/workspaces/${workspaceId}/sessions`,
      { method: "POST", body: JSON.stringify(input) },
    ),
  command: (
    sessionId: string,
    input: { type: string; expectedVersion: number; payload?: Record<string, unknown> },
  ) =>
    request<{ session: Session }>(`/sessions/${sessionId}/commands`, {
      method: "POST",
      body: JSON.stringify({ ...input, payload: input.payload ?? {} }),
      headers: { "Idempotency-Key": crypto.randomUUID() },
    }),
  resolveApproval: (approvalId: string, decision: "approved" | "rejected") =>
    request(`/approvals/${approvalId}/resolve`, {
      method: "POST",
      body: JSON.stringify({ decision }),
      headers: { "Idempotency-Key": crypto.randomUUID() },
    }),
  handoff: (sessionId: string, controllerUserId: string, expectedVersion: number) =>
    request<{ session: Session }>(`/sessions/${sessionId}/handoff`, {
      method: "POST",
      body: JSON.stringify({ controllerUserId, expectedVersion }),
      headers: { "Idempotency-Key": crypto.randomUUID() },
    }),
  invite: (organizationId: string, email: string, role: string) =>
    request<{ acceptUrl: string }>(`/organizations/${organizationId}/invitations`, {
      method: "POST",
      body: JSON.stringify({ email, role }),
    }),
  acceptInvitation: (
    token: string,
    input: { email: string; name: string; password: string },
  ) =>
    request<{ user: User; organization: Organization }>(
      `/invitations/${encodeURIComponent(token)}/accept`,
      { method: "POST", body: JSON.stringify(input) },
    ),
};
