import { FormEvent, useCallback, useEffect, useMemo, useState } from "react";
import {
  AgentManifest,
  AgentVersion,
  APIError,
  AuthConfig,
  AuditEntry,
  Checkpoint,
  MCPServer,
  ModelProvider,
  Organization,
  OrganizationMember,
  ProviderModel,
  SecretMetadata,
  Session,
  SessionEvent,
  SessionModelSelection,
  Skill,
  User,
  Workspace,
  api,
} from "./api";

export const sampleManifest: AgentManifest = {
  apiVersion: "agent-platform.io/v1alpha1",
  kind: "Agent",
  metadata: { name: "research-report", version: "0.1.0" },
  runtime: {
    image: "multiplayer-agent-platform/research-report-agent:local",
    command: [],
    user: "10001:10001",
    timeoutSeconds: 900,
    resources: { cpus: 0.5, memoryMB: 256, pidsLimit: 64 },
  },
  models: [],
  mcpServers: [],
  skills: [],
  secrets: [],
  network: { egressAllow: [] },
  collaboration: { allowIntervention: true, allowHandoff: true },
};

function useAsyncError() {
  const [error, setError] = useState("");
  return {
    error,
    clear: () => setError(""),
    capture: (value: unknown) =>
      setError(value instanceof Error ? value.message : "An unexpected error occurred."),
  };
}

export function Auth({ onAuthenticated }: { onAuthenticated: (user: User) => void }) {
  const [mode, setMode] = useState<"login" | "bootstrap">("bootstrap");
  const [busy, setBusy] = useState(false);
  const [authConfig, setAuthConfig] = useState<AuthConfig | null>(null);
  const { error, clear, capture } = useAsyncError();
  // The callback bounces failures back here rather than rendering a raw error.
  const [ssoError] = useState(() =>
    new URLSearchParams(window.location.search).get("ssoError") ?? "",
  );

  useEffect(() => {
    void api.authConfig().then(setAuthConfig).catch(() => setAuthConfig(null));
  }, []);

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    clear();
    setBusy(true);
    const data = new FormData(event.currentTarget);
    try {
      const response =
        mode === "bootstrap"
          ? await api.bootstrap({
              name: String(data.get("name")),
              email: String(data.get("email")),
              password: String(data.get("password")),
            })
          : await api.login({
              email: String(data.get("email")),
              password: String(data.get("password")),
            });
      onAuthenticated(response.user);
    } catch (value) {
      if (value instanceof APIError && value.status === 409 && mode === "bootstrap") {
        setMode("login");
        capture(new Error("This installation is already configured. Sign in instead."));
      } else {
        capture(value);
      }
    } finally {
      setBusy(false);
    }
  }

  return (
    <main className="auth-shell">
      <section className="auth-story">
        <div className="brand-mark">M</div>
        <p className="eyebrow">MULTIPLAYER AGENT RUNTIME</p>
        <h1>Keep humans in the loop while agents do the work.</h1>
        <p className="lede">
          Observe, steer, approve, and hand off long-running agent sessions from one shared
          workspace.
        </p>
        <div className="signal-grid">
          <span>Self-hosted</span><span>Event sourced</span><span>Runtime isolated</span>
        </div>
      </section>
      <section className="auth-panel">
        <div className="auth-card">
          <p className="eyebrow">{mode === "bootstrap" ? "FIRST RUN" : "WELCOME BACK"}</p>
          <h2>{mode === "bootstrap" ? "Create the installation owner" : "Sign in"}</h2>
          <p className="muted">
            {mode === "bootstrap"
              ? "The first account controls installation-wide settings."
              : "Use your organization account to continue."}
          </p>
          <form onSubmit={submit}>
            {mode === "bootstrap" && (
              <label>
                Display name
                <input name="name" required autoComplete="name" placeholder="Ada Lovelace" />
              </label>
            )}
            <label>
              Email
              <input name="email" required type="email" autoComplete="email" placeholder="you@company.com" />
            </label>
            <label>
              Password
              <input
                name="password"
                required
                minLength={12}
                type="password"
                autoComplete={mode === "login" ? "current-password" : "new-password"}
                placeholder="At least 12 characters"
              />
            </label>
            {(error || ssoError) && <div className="error-banner">{error || ssoError}</div>}
            <button className="primary wide" disabled={busy}>
              {busy ? "Working…" : mode === "bootstrap" ? "Initialize platform" : "Sign in"}
            </button>
          </form>
          {authConfig?.oidcEnabled && (
            <>
              <div className="auth-divider"><span>or</span></div>
              {/* A full navigation, not fetch: the provider redirect must own the tab. */}
              <a className="secondary wide sso-button" href="/api/v1/auth/oidc/start">
                Continue with {authConfig.oidcLabel || "single sign-on"}
              </a>
            </>
          )}
          <button className="text-button" onClick={() => { clear(); setMode(mode === "login" ? "bootstrap" : "login"); }}>
            {mode === "login" ? "Set up a new installation" : "This installation is already configured"}
          </button>
        </div>
      </section>
    </main>
  );
}

function AcceptInvitation({
  token,
  onAccepted,
}: {
  token: string;
  onAccepted: (user: User) => void;
}) {
  const [busy, setBusy] = useState(false);
  const { error, clear, capture } = useAsyncError();

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    clear();
    setBusy(true);
    const data = new FormData(event.currentTarget);
    try {
      const response = await api.acceptInvitation(token, {
        name: String(data.get("name")),
        email: String(data.get("email")),
        password: String(data.get("password")),
      });
      window.history.replaceState({}, "", "/");
      onAccepted(response.user);
    } catch (value) {
      capture(value);
    } finally {
      setBusy(false);
    }
  }

  return (
    <main className="auth-shell">
      <section className="auth-story">
        <div className="brand-mark">M</div>
        <p className="eyebrow">TEAM INVITATION</p>
        <h1>Join the shared Agent workspace.</h1>
        <p className="lede">Create your account to observe, steer, and approve collaborative sessions.</p>
      </section>
      <section className="auth-panel">
        <div className="auth-card">
          <p className="eyebrow">ACCEPT INVITATION</p>
          <h2>Create your account</h2>
          <form onSubmit={submit}>
            <label>Display name<input name="name" required autoComplete="name" /></label>
            <label>Email<input name="email" required type="email" autoComplete="email" /></label>
            <label>
              Password
              <input name="password" required minLength={12} type="password" autoComplete="new-password" />
            </label>
            {error && <div className="error-banner">{error}</div>}
            <button className="primary wide" disabled={busy}>
              {busy ? "Joining…" : "Accept invitation"}
            </button>
          </form>
        </div>
      </section>
    </main>
  );
}

function EmptyState({
  title,
  message,
  action,
}: {
  title: string;
  message: string;
  action?: React.ReactNode;
}) {
  return (
    <div className="empty-state">
      <div className="empty-orbit"><span /></div>
      <h3>{title}</h3>
      <p>{message}</p>
      {action}
    </div>
  );
}

function CreateInline({
  placeholder,
  label,
  onCreate,
}: {
  placeholder: string;
  label: string;
  onCreate: (name: string) => Promise<void>;
}) {
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  return (
    <form
      className="inline-create"
      onSubmit={async (event) => {
        event.preventDefault();
        if (!name.trim()) return;
        setBusy(true);
        try {
          await onCreate(name.trim());
          setName("");
        } finally {
          setBusy(false);
        }
      }}
    >
      <input value={name} onChange={(event) => setName(event.target.value)} placeholder={placeholder} />
      <button className="secondary" disabled={busy}>{busy ? "…" : label}</button>
    </form>
  );
}

export function TimelineEvent({
  event,
  onApproval,
  approvalResolved,
}: {
  event: SessionEvent;
  onApproval: (id: string, decision: "approved" | "rejected") => void;
  approvalResolved: boolean;
}) {
  const payload = event.payload ?? {};
  const message = String(payload.message ?? payload.content ?? "");
  const approvalId = String(payload.approvalId ?? "");
  const artifactId = String(payload.id ?? "");
  const artifactName = String(payload.name ?? "Download artifact");
  const icon =
    event.type.includes("approval") ? "!" :
    event.type.includes("failed") ? "×" :
    event.type.includes("completed") ? "✓" :
    event.type.includes("tool") ? "↗" :
    event.actor.type === "user" ? "U" : "A";
  return (
    <article className={`event-card ${event.type.includes("approval") ? "approval" : ""}`}>
      <div className="event-icon">{icon}</div>
      <div className="event-body">
        <div className="event-meta">
          <span>{event.type.replaceAll(".", " / ")}</span>
          <time>{new Date(event.occurredAt).toLocaleTimeString()}</time>
          <code>#{event.sequence}</code>
        </div>
        {message && <div className="event-message">{message}</div>}
        {event.type === "approval.requested" && approvalId && !approvalResolved && (
          <div className="approval-actions">
            <button className="primary small" onClick={() => onApproval(approvalId, "approved")}>Approve</button>
            <button className="danger small" onClick={() => onApproval(approvalId, "rejected")}>Reject</button>
          </div>
        )}
        {event.type === "artifact.created" && artifactId && (
          <a className="artifact-link" href={`/api/v1/artifacts/${artifactId}/content`}>
            <span>↓</span>
            <span><strong>{artifactName}</strong><small>{String(payload.contentType ?? "application/octet-stream")} · {String(payload.size ?? 0)} bytes</small></span>
          </a>
        )}
        {!message && event.type !== "approval.requested" && (
          <pre>{JSON.stringify(payload, null, 2)}</pre>
        )}
      </div>
    </article>
  );
}

export function SessionModelControl({ session }: { session: Session }) {
  const [items, setItems] = useState<SessionModelSelection[]>([]);
  const [providers, setProviders] = useState<ModelProvider[]>([]);
  const [drafts, setDrafts] = useState<Record<string, { providerId: string; model: string }>>({});
  const [catalogs, setCatalogs] = useState<Record<string, ProviderModel[]>>({});
  const [busy, setBusy] = useState("");
  const { error, capture, clear } = useAsyncError();
  const terminal = ["succeeded", "failed", "cancelled"].includes(session.state);

  const loadCatalog = useCallback(async (providerId: string) => {
    if (!providerId || catalogs[providerId]) return;
    try {
      const response = await api.providerModels(providerId);
      setCatalogs((current) => ({ ...current, [providerId]: response.items ?? [] }));
    } catch (value) {
      capture(value);
      setCatalogs((current) => ({ ...current, [providerId]: [] }));
    }
  }, [catalogs]);

  const refresh = useCallback(async () => {
    try {
      const [selectionResult, providerResult] = await Promise.all([
        api.sessionModels(session.id),
        api.modelProviders(session.organizationId),
      ]);
      setItems(selectionResult.items ?? []);
      setProviders(providerResult.items ?? []);
      const next: Record<string, { providerId: string; model: string }> = {};
      for (const item of selectionResult.items ?? []) {
        next[item.bindingName] = { providerId: item.providerId, model: item.model };
      }
      setDrafts(next);
    } catch (value) {
      capture(value);
    }
  }, [session.id, session.organizationId]);

  useEffect(() => void refresh(), [refresh]);

  if (items.length === 0) return null;
  return (
    <div className="rail-card model-control">
      <p className="eyebrow">SESSION MODEL</p>
      <p className="muted compact">Switching applies to the next gateway request.</p>
      {items.map((item) => {
        const draft = drafts[item.bindingName] ?? { providerId: item.providerId, model: item.model };
        const models = catalogs[draft.providerId] ?? [];
        return (
          <div className="model-binding-control" key={item.bindingName}>
            <div className="binding-heading">
              <strong>{item.bindingName}</strong>
              {item.overridden && <span className="override-badge">session override</span>}
            </div>
            <select
              value={draft.providerId}
              disabled={terminal}
              onChange={(event) => {
                const providerId = event.target.value;
                setDrafts((current) => ({
                  ...current,
                  [item.bindingName]: { providerId, model: "" },
                }));
                clear();
                void loadCatalog(providerId);
              }}
            >
              {providers.map((provider) => (
                <option key={provider.id} value={provider.id}>{provider.name}</option>
              ))}
            </select>
            <input
              list={`models-${item.bindingName}`}
              value={draft.model}
              disabled={terminal}
              placeholder="Select or enter a model"
              onFocus={() => void loadCatalog(draft.providerId)}
              onChange={(event) => setDrafts((current) => ({
                ...current,
                [item.bindingName]: { ...draft, model: event.target.value },
              }))}
            />
            <datalist id={`models-${item.bindingName}`}>
              {models.map((model) => <option key={model.id} value={model.id} />)}
            </datalist>
            <button
              className="secondary wide"
              disabled={terminal || busy === item.bindingName || !draft.providerId || !draft.model}
              onClick={async () => {
                clear();
                setBusy(item.bindingName);
                try {
                  await api.switchSessionModel(session.id, item.bindingName, draft);
                  await refresh();
                } catch (value) {
                  capture(value);
                } finally {
                  setBusy("");
                }
              }}
            >
              {busy === item.bindingName ? "Switching..." : "Use this model"}
            </button>
          </div>
        );
      })}
      {error && <div className="error-banner compact">{error}</div>}
    </div>
  );
}

export function SessionView({
  sessionId,
  onBack,
  currentUserId,
  organizationRole,
  agentVersions,
  onFork,
}: {
  sessionId: string;
  onBack: () => void;
  currentUserId: string;
  organizationRole?: Organization["role"];
  agentVersions: AgentVersion[];
  onFork: (sessionId: string) => void;
}) {
  const [session, setSession] = useState<Session | null>(null);
  const [events, setEvents] = useState<SessionEvent[]>([]);
  const [instruction, setInstruction] = useState("");
  const [connected, setConnected] = useState(false);
  const [members, setMembers] = useState<OrganizationMember[]>([]);
  const [checkpoints, setCheckpoints] = useState<Checkpoint[]>([]);
  const [handoffTarget, setHandoffTarget] = useState("");
  const [handoffBusy, setHandoffBusy] = useState(false);
  const [forkBusy, setForkBusy] = useState("");
  const { error, capture } = useAsyncError();

  const refreshSession = useCallback(async () => {
    try {
      setSession(await api.session(sessionId));
    } catch (value) {
      capture(value);
    }
  }, [sessionId]);

  useEffect(() => {
    void refreshSession();
    const stream = new EventSource(`/api/v1/sessions/${sessionId}/events?afterSequence=0`, {
      withCredentials: true,
    });
    stream.addEventListener("open", () => setConnected(true));
    stream.addEventListener("error", () => setConnected(false));
    stream.addEventListener("session.event", (raw) => {
      const event = JSON.parse((raw as MessageEvent).data) as SessionEvent;
      setEvents((current) =>
        current.some((item) => item.sequence === event.sequence)
          ? current
          : [...current, event].sort((a, b) => a.sequence - b.sequence),
      );
      if (
        event.type.startsWith("session.") ||
        event.type === "approval.requested" ||
        event.type === "approval.resolved"
      ) {
        void refreshSession();
      }
    });
    return () => stream.close();
  }, [sessionId, refreshSession]);

  useEffect(() => {
    if (!session) return;
    void Promise.all([
      api.organizationMembers(session.organizationId),
      api.checkpoints(session.id),
    ]).then(([memberResult, checkpointResult]) => {
      const nextMembers = memberResult.items ?? [];
      setMembers(nextMembers);
      setCheckpoints(checkpointResult.items ?? []);
      setHandoffTarget((current) =>
        current || nextMembers.find((item) => item.userId !== session.controllerUserId)?.userId || "",
      );
    }).catch(capture);
  }, [session?.id, session?.organizationId, session?.controllerUserId]);

  async function command(type: string, payload: Record<string, unknown> = {}) {
    if (!session) return;
    try {
      const response = await api.command(session.id, {
        type,
        expectedVersion: session.version,
        payload,
      });
      setSession(response.session);
    } catch (value) {
      capture(value);
      await refreshSession();
    }
  }

  async function resolvePendingApproval(id: string, decision: "approved" | "rejected") {
    try {
      await api.resolveApproval(id, decision);
      await refreshSession();
    } catch (value) {
      capture(value);
    }
  }

  if (!session) return <div className="loading-screen">Loading session…</div>;
  const terminal = ["succeeded", "failed", "cancelled"].includes(session.state);
  const handoffAllowed =
    agentVersions.find((item) => item.id === session.agentVersionId)
      ?.manifest.collaboration.allowHandoff ?? false;
  const resolvedApprovals = new Set(
    events
      .filter((event) => event.type === "approval.resolved")
      .map((event) => String(event.payload?.approvalId ?? "")),
  );
  const pendingApproval = [...events].reverse().find(
    (event) =>
      event.type === "approval.requested" &&
      !resolvedApprovals.has(String(event.payload?.approvalId ?? "")),
  );
  const pendingApprovalId = String(pendingApproval?.payload?.approvalId ?? "");
  return (
    <div className="session-page">
      <header className="session-header">
        <button className="back-button" onClick={onBack}>← Sessions</button>
        <div>
          <p className="eyebrow">LIVE SESSION</p>
          <h2>{session.id.slice(0, 8)}</h2>
        </div>
        <div className="session-status">
          <span className={`connection ${connected ? "online" : ""}`} />
          {connected ? "Live" : "Reconnecting"}
          <span className={`status-pill ${session.state}`}>{session.state.replace("_", " ")}</span>
        </div>
      </header>
      <div className="session-layout">
        <main className="timeline">
          {pendingApproval && pendingApprovalId && (
            <section className="approval-notice">
              <div>
                <p className="eyebrow">ACTION REQUIRED</p>
                <strong>{String(pendingApproval.payload.message ?? "This Agent is waiting for approval.")}</strong>
                <small>The Agent can still answer instructions while this decision is pending.</small>
              </div>
              <div className="approval-actions">
                <button className="primary small" onClick={() => void resolvePendingApproval(pendingApprovalId, "approved")}>Approve</button>
                <button className="danger small" onClick={() => void resolvePendingApproval(pendingApprovalId, "rejected")}>Reject</button>
              </div>
            </section>
          )}
          {events.length === 0 ? (
            <EmptyState title="Waiting for the first event" message="The runtime worker will claim this session shortly." />
          ) : (
            events.map((event) => (
              <TimelineEvent
                key={event.eventId}
                event={event}
                approvalResolved={resolvedApprovals.has(String(event.payload?.approvalId ?? ""))}
                onApproval={(id, decision) => void resolvePendingApproval(id, decision)}
              />
            ))
          )}
        </main>
        <aside className="control-rail">
          <SessionModelControl session={session} />
          <div className="rail-card">
            <p className="eyebrow">RUNTIME CONTROL</p>
            <div className="control-grid">
              {session.state === "running" && <button className="secondary" onClick={() => command("pause")}>Pause</button>}
              {session.state === "paused" && <button className="primary" onClick={() => command("resume")}>Resume</button>}
              {!terminal && <button className="danger" onClick={() => command("cancel")}>Cancel</button>}
            </div>
          </div>
          {members.length > 1 && handoffAllowed && (
            <div className="rail-card">
              <p className="eyebrow">CONTROLLER HANDOFF</p>
              <p className="muted compact">Transfer control to another organization member.</p>
              <select
                className="wide"
                value={handoffTarget}
                disabled={
                  terminal || handoffBusy ||
                  (session.controllerUserId !== currentUserId &&
                    organizationRole !== "owner" && organizationRole !== "admin")
                }
                onChange={(event) => setHandoffTarget(event.target.value)}
              >
                <option value="">Select member</option>
                {members
                  .filter((member) => member.userId !== session.controllerUserId)
                  .map((member) => (
                    <option key={member.userId} value={member.userId}>
                      {member.name} · {member.role}
                    </option>
                  ))}
              </select>
              <button
                className="secondary wide rail-action"
                disabled={
                  terminal || handoffBusy || !handoffTarget ||
                  (session.controllerUserId !== currentUserId &&
                    organizationRole !== "owner" && organizationRole !== "admin")
                }
                onClick={async () => {
                  setHandoffBusy(true);
                  try {
                    const response = await api.handoff(session.id, handoffTarget, session.version);
                    setSession(response.session);
                    setHandoffTarget("");
                  } catch (value) {
                    capture(value);
                    await refreshSession();
                  } finally {
                    setHandoffBusy(false);
                  }
                }}
              >
                {handoffBusy ? "Transferring…" : "Transfer control"}
              </button>
            </div>
          )}
          <div className="rail-card">
            <p className="eyebrow">ADD INSTRUCTION</p>
            <textarea
              value={instruction}
              onChange={(event) => setInstruction(event.target.value)}
              placeholder="Clarify the goal or correct the approach…"
              rows={5}
              disabled={terminal}
            />
            <button
              className="primary wide"
              disabled={terminal || !instruction.trim()}
              onClick={async () => {
                await command("instruction", { content: instruction });
                setInstruction("");
              }}
            >
              Send to agent
            </button>
          </div>
          <div className="rail-card facts">
            <p className="eyebrow">SESSION FACTS</p>
            <dl>
              <dt>Version</dt><dd>{session.version}</dd>
              <dt>Controller</dt><dd title={session.controllerUserId}>{session.controllerUserId.slice(0, 8)}</dd>
              <dt>Started</dt><dd>{new Date(session.createdAt).toLocaleString()}</dd>
              <dt>Events</dt><dd>{events.length}</dd>
            </dl>
          </div>
          {checkpoints.length > 0 && (
            <div className="rail-card checkpoint-list">
              <p className="eyebrow">CHECKPOINTS</p>
              {checkpoints.map((checkpoint) => (
                <div className="checkpoint-item" key={checkpoint.id}>
                  <a href={`/api/v1/checkpoints/${checkpoint.id}/content`}>
                    <strong>{checkpoint.format}</strong>
                    <small>{new Date(checkpoint.createdAt).toLocaleString()} · {checkpoint.id.slice(0, 8)}</small>
                  </a>
                  <button
                    className="secondary small"
                    disabled={forkBusy === checkpoint.id}
                    onClick={async () => {
                      setForkBusy(checkpoint.id);
                      try {
                        const child = await api.createSession(
                          session.organizationId,
                          session.workspaceId,
                          {
                            agentVersionId: session.agentVersionId,
                            input: session.input,
                            parentSessionId: session.id,
                            checkpointId: checkpoint.id,
                          },
                        );
                        onFork(child.id);
                      } catch (value) {
                        capture(value);
                      } finally {
                        setForkBusy("");
                      }
                    }}
                  >
                    {forkBusy === checkpoint.id ? "Starting…" : "Resume as new Session"}
                  </button>
                </div>
              ))}
            </div>
          )}
          {error && <div className="error-banner">{error}</div>}
        </aside>
      </div>
    </div>
  );
}

function ExtensionSettings({
  organizationId,
  onClose,
}: {
  organizationId: string;
  onClose: () => void;
}) {
  const [secrets, setSecrets] = useState<SecretMetadata[]>([]);
  const [providers, setProviders] = useState<ModelProvider[]>([]);
  const [servers, setServers] = useState<MCPServer[]>([]);
  const [skills, setSkills] = useState<Skill[]>([]);
  const [busy, setBusy] = useState("");
  // stdio servers are registered with an image and command instead of a URL.
  const [mcpTransport, setMCPTransport] = useState<MCPServer["transport"]>("streamable-http");
  const { error, capture, clear } = useAsyncError();

  const refresh = useCallback(async () => {
    if (!organizationId) return;
    try {
      const [secretResult, providerResult, serverResult, skillResult] = await Promise.all([
        api.secrets(organizationId),
        api.modelProviders(organizationId),
        api.mcpServers(organizationId),
        api.skills(organizationId),
      ]);
      setSecrets(secretResult.items ?? []);
      setProviders(providerResult.items ?? []);
      setServers(serverResult.items ?? []);
      setSkills(skillResult.items ?? []);
    } catch (value) {
      capture(value);
    }
  }, [organizationId]);

  useEffect(() => void refresh(), [refresh]);

  async function submit(
    kind: string,
    event: FormEvent<HTMLFormElement>,
    action: (data: FormData) => Promise<unknown>,
  ) {
    event.preventDefault();
    clear();
    setBusy(kind);
    try {
      await action(new FormData(event.currentTarget));
      event.currentTarget.reset();
      await refresh();
    } catch (value) {
      capture(value);
    } finally {
      setBusy("");
    }
  }

  return (
    <div className="modal-backdrop" onMouseDown={onClose}>
      <section className="modal extensions-modal" onMouseDown={(event) => event.stopPropagation()}>
        <div className="modal-header">
          <div>
            <p className="eyebrow">ORGANIZATION CAPABILITIES</p>
            <h2>Extensions and gateways</h2>
          </div>
          <button className="icon-button" onClick={onClose}>x</button>
        </div>
        <p className="muted">
          Credentials stay encrypted in the control plane. Agents receive only bound gateway access
          or explicitly mounted runtime secrets.
        </p>
        <div className="extensions-grid">
          <section className="extension-card">
            <p className="eyebrow">SECRETS</p>
            <h3>Encrypted credentials</h3>
            <div className="registry-list">
              {secrets.map((item) => <span key={item.id}><strong>{item.name}</strong><code>{item.id.slice(0, 8)}</code></span>)}
            </div>
            <form onSubmit={(event) => void submit("secret", event, (data) =>
              api.createSecret(organizationId, {
                name: String(data.get("name")),
                value: String(data.get("value")),
                description: String(data.get("description")),
              }))}>
              <input name="name" required placeholder="openai-production" />
              <input name="description" placeholder="Optional description" />
              <input name="value" required type="password" autoComplete="new-password" placeholder="Secret value" />
              <button className="secondary wide" disabled={busy === "secret"}>Save encrypted secret</button>
            </form>
          </section>

          <section className="extension-card">
            <p className="eyebrow">MODEL GATEWAY</p>
            <h3>OpenAI-compatible providers</h3>
            <div className="registry-list">
              {providers.map((item) => <span key={item.id}><strong>{item.name}</strong><small>{item.baseUrl}</small></span>)}
            </div>
            <form onSubmit={(event) => void submit("provider", event, (data) =>
              api.createModelProvider(organizationId, {
                name: String(data.get("name")),
                baseUrl: String(data.get("baseUrl")),
                secretId: String(data.get("secretId")),
              }))}>
              <input name="name" required placeholder="OpenAI" />
              <input name="baseUrl" required type="url" defaultValue="https://api.openai.com/v1" />
              <select name="secretId" required defaultValue="">
                <option value="" disabled>Select credential</option>
                {secrets.map((item) => <option key={item.id} value={item.id}>{item.name}</option>)}
              </select>
              <button className="secondary wide" disabled={busy === "provider" || secrets.length === 0}>Add provider</button>
            </form>
          </section>

          <section className="extension-card">
            <p className="eyebrow">MCP REGISTRY</p>
            <h3>Tool servers</h3>
            <div className="registry-list">
              {servers.map((item) => <span key={item.id}><strong>{item.name}</strong><small>{item.transport}</small></span>)}
            </div>
            <form onSubmit={(event) => void submit("mcp", event, (data) =>
              api.createMCPServer(organizationId, {
                name: String(data.get("name")),
                transport: String(data.get("transport")) as "streamable-http" | "sse" | "stdio",
                endpoint: String(data.get("endpoint")),
                image: String(data.get("image")) || undefined,
                command: String(data.get("command")).split(" ").filter(Boolean),
                secretId: String(data.get("secretId")) || undefined,
              }))}>
              <input name="name" required placeholder="documentation-tools" />
              <select name="transport" value={mcpTransport} onChange={(event) => setMCPTransport(event.target.value as MCPServer["transport"])}>
                <option value="streamable-http">Streamable HTTP</option>
                <option value="sse">SSE</option>
                <option value="stdio">stdio</option>
              </select>
              {mcpTransport === "stdio" ? (
                <>
                  <input name="image" required placeholder="example/mcp-docs:1.4.0" />
                  <input name="command" required placeholder="mcp-docs --stdio" />
                </>
              ) : (
                <input name="endpoint" required type="url" placeholder="https://mcp.example.com/mcp" />
              )}
              <select name="secretId" defaultValue="">
                <option value="">No credential</option>
                {secrets.map((item) => <option key={item.id} value={item.id}>{item.name}</option>)}
              </select>
              <button className="secondary wide" disabled={busy === "mcp"}>Register MCP server</button>
            </form>
          </section>

          <section className="extension-card">
            <p className="eyebrow">SKILL REGISTRY</p>
            <h3>Versioned instructions</h3>
            <div className="registry-list">
              {skills.map((item) => <span key={item.id}><strong>{item.name}@{item.version}</strong><code>{item.digest.slice(0, 8)}</code></span>)}
            </div>
            <form onSubmit={(event) => void submit("skill", event, (data) =>
              api.createSkill(organizationId, {
                name: String(data.get("name")),
                version: String(data.get("version")),
                description: String(data.get("description")),
                content: { instructions: String(data.get("instructions")) },
              }))}>
              <input name="name" required placeholder="research-review" />
              <input name="version" required placeholder="1.0.0" />
              <input name="description" placeholder="Optional description" />
              <textarea name="instructions" required rows={4} placeholder="Skill instructions" />
              <button className="secondary wide" disabled={busy === "skill"}>Publish skill</button>
            </form>
          </section>
        </div>
        {error && <div className="error-banner">{error}</div>}
      </section>
    </div>
  );
}

/**
 * Text field backed by a string array.
 *
 * The raw text is held locally and only the parsed array is pushed upward.
 * Binding the field directly to `array.join(separator)` makes it impossible to
 * type a separator: the empty trailing entry is filtered away on the same
 * keystroke, so the character never survives to be displayed.
 */
function ListInput({
  value,
  separator,
  multiline,
  onChange,
  ...rest
}: {
  value: string[];
  separator: "," | "\n";
  multiline?: boolean;
  onChange: (next: string[]) => void;
  placeholder?: string;
  rows?: number;
}) {
  const display = separator === "," ? ", " : "\n";
  const parse = (text: string) =>
    text.split(separator).map((item) => item.trim()).filter(Boolean);
  const [text, setText] = useState(() => value.join(display));
  const upstream = value.join(" ");

  // Adopt upstream edits (the JSON tab, a removed binding) without discarding
  // in-progress typing, which already parses to the same array.
  useEffect(() => {
    setText((current) => (parse(current).join(" ") === upstream ? current : value.join(display)));
  }, [upstream]);

  const props = {
    ...rest,
    value: text,
    onChange: (event: { target: { value: string } }) => {
      setText(event.target.value);
      onChange(parse(event.target.value));
    },
  };
  return multiline ? <textarea {...props} /> : <input {...props} />;
}

export function AgentRegistrationModal({
  organizationId,
  workspaceId,
  initialText,
  onClose,
  onPublished,
}: {
  organizationId: string;
  workspaceId: string;
  initialText: string;
  onClose: () => void;
  onPublished: (manifest: AgentManifest) => Promise<void>;
}) {
  const [mode, setMode] = useState<"form" | "json">("form");
  const [draft, setDraft] = useState<AgentManifest>(() => JSON.parse(initialText));
  const [jsonText, setJsonText] = useState(initialText);
  const [providers, setProviders] = useState<ModelProvider[]>([]);
  const [secrets, setSecrets] = useState<SecretMetadata[]>([]);
  const [servers, setServers] = useState<MCPServer[]>([]);
  const [skills, setSkills] = useState<Skill[]>([]);
  const [catalogs, setCatalogs] = useState<Record<string, ProviderModel[]>>({});
  const [busy, setBusy] = useState(false);
  const { error, capture, clear } = useAsyncError();

  useEffect(() => {
    void Promise.all([
      api.modelProviders(organizationId),
      api.secrets(organizationId),
      api.mcpServers(organizationId),
      api.skills(organizationId),
    ]).then(([providerResult, secretResult, serverResult, skillResult]) => {
      setProviders(providerResult.items ?? []);
      setSecrets(secretResult.items ?? []);
      setServers(serverResult.items ?? []);
      setSkills(skillResult.items ?? []);
    }).catch(capture);
  }, [organizationId]);

  function commit(next: AgentManifest) {
    setDraft(next);
    setJsonText(JSON.stringify(next, null, 2));
  }

  function edit(mutator: (next: AgentManifest) => void) {
    const next = structuredClone(draft);
    mutator(next);
    commit(next);
  }

  async function loadModels(providerId: string) {
    if (!providerId || catalogs[providerId]) return;
    try {
      const response = await api.providerModels(providerId);
      setCatalogs((current) => ({ ...current, [providerId]: response.items ?? [] }));
    } catch (value) {
      capture(value);
      setCatalogs((current) => ({ ...current, [providerId]: [] }));
    }
  }

  function switchMode(nextMode: "form" | "json") {
    clear();
    if (nextMode === "form") {
      try {
        const parsed = JSON.parse(jsonText) as AgentManifest;
        setDraft(parsed);
      } catch {
        capture(new Error("Fix the JSON syntax before switching to form mode."));
        return;
      }
    } else {
      setJsonText(JSON.stringify(draft, null, 2));
    }
    setMode(nextMode);
  }

  const modelBindings = draft.models ?? [];
  const secretBindings = draft.secrets ?? [];
  const skillBindings = draft.skills ?? [];
  const mcpBindings = draft.mcpServers ?? [];

  return (
    <div className="modal-backdrop" onMouseDown={onClose}>
      <section className="modal agent-editor-modal" onMouseDown={(event) => event.stopPropagation()}>
        <div className="modal-header">
          <div>
            <p className="eyebrow">IMMUTABLE AGENT VERSION</p>
            <h2>Register an agent</h2>
          </div>
          <button className="icon-button" onClick={onClose}>x</button>
        </div>
        <div className="editor-mode-tabs">
          <button className={mode === "form" ? "active" : ""} onClick={() => switchMode("form")}>
            Guided form
          </button>
          <button className={mode === "json" ? "active" : ""} onClick={() => switchMode("json")}>
            JSON
          </button>
        </div>

        {mode === "json" ? (
          <textarea
            className="code-editor"
            value={jsonText}
            onChange={(event) => setJsonText(event.target.value)}
            rows={28}
            spellCheck={false}
          />
        ) : (
          <div className="agent-form">
            <fieldset>
              <legend>Identity</legend>
              <div className="form-grid two">
                <label>Agent name<input value={draft.metadata.name} onChange={(event) => edit((next) => { next.metadata.name = event.target.value; })} /></label>
                <label>Version<input value={draft.metadata.version} onChange={(event) => edit((next) => { next.metadata.version = event.target.value; })} placeholder="1.0.0" /></label>
              </div>
            </fieldset>

            <fieldset>
              <legend>Runtime</legend>
              <div className="form-grid two">
                <label className="span-two">Container image<input value={draft.runtime.image} onChange={(event) => edit((next) => { next.runtime.image = event.target.value; })} /></label>
                <label>Runtime user<input value={draft.runtime.user ?? ""} onChange={(event) => edit((next) => { next.runtime.user = event.target.value; })} placeholder="10001:10001" /></label>
                <label>Timeout (seconds)<input type="number" min={1} value={draft.runtime.timeoutSeconds} onChange={(event) => edit((next) => { next.runtime.timeoutSeconds = Number(event.target.value); })} /></label>
                <label>CPU<input type="number" min={0.1} step={0.1} value={draft.runtime.resources.cpus} onChange={(event) => edit((next) => { next.runtime.resources.cpus = Number(event.target.value); })} /></label>
                <label>Memory (MB)<input type="number" min={64} value={draft.runtime.resources.memoryMB} onChange={(event) => edit((next) => { next.runtime.resources.memoryMB = Number(event.target.value); })} /></label>
                <label>PID limit<input type="number" min={1} value={draft.runtime.resources.pidsLimit} onChange={(event) => edit((next) => { next.runtime.resources.pidsLimit = Number(event.target.value); })} /></label>
                <label className="span-two">Command, one argument per line<ListInput
                  multiline
                  rows={4}
                  separator={"\n"}
                  value={draft.runtime.command ?? []}
                  onChange={(command) => edit((next) => { next.runtime.command = command; })}
                /></label>
              </div>
            </fieldset>

            <fieldset>
              <div className="fieldset-heading">
                <legend>Model bindings</legend>
                <button className="text-button" onClick={() => edit((next) => {
                  next.models = [...(next.models ?? []), {
                    name: next.models?.length ? `model-${next.models.length + 1}` : "primary",
                    providerRef: providers[0]?.id ?? "", model: "", mode: "gateway",
                  }];
                })}>+ Add model</button>
              </div>
              {modelBindings.length === 0 && <p className="muted">No model binding. This Agent cannot use the Model Gateway.</p>}
              {modelBindings.map((binding, index) => (
                <div className="binding-row model-row" key={`${binding.name}-${index}`}>
                  <label>Binding name<input value={binding.name} onChange={(event) => edit((next) => { next.models![index].name = event.target.value; })} /></label>
                  <label>Provider<select value={binding.providerRef} onChange={(event) => {
                    const providerId = event.target.value;
                    edit((next) => { next.models![index].providerRef = providerId; next.models![index].model = ""; });
                    void loadModels(providerId);
                  }}>
                    <option value="">Select provider</option>
                    {providers.map((provider) => <option key={provider.id} value={provider.id}>{provider.name}</option>)}
                  </select></label>
                  <label>Model<input
                    list={`register-models-${index}`}
                    value={binding.model}
                    placeholder="Select or enter model"
                    onFocus={() => void loadModels(binding.providerRef)}
                    onChange={(event) => edit((next) => { next.models![index].model = event.target.value; })}
                  /></label>
                  <datalist id={`register-models-${index}`}>
                    {(catalogs[binding.providerRef] ?? []).map((model) => <option key={model.id} value={model.id} />)}
                  </datalist>
                  <button className="icon-button remove" onClick={() => edit((next) => { next.models = next.models!.filter((_, itemIndex) => itemIndex !== index); })}>x</button>
                </div>
              ))}
            </fieldset>

            <fieldset>
              <div className="fieldset-heading">
                <legend>Runtime secrets</legend>
                <button className="text-button" onClick={() => edit((next) => {
                  next.secrets = [...(next.secrets ?? []), {
                    secretRef: secrets[0]?.id ?? "",
                    mountPath: `/run/secrets/agent-platform/secret-${(next.secrets?.length ?? 0) + 1}`,
                  }];
                })}>+ Add secret</button>
              </div>
              {secretBindings.map((binding, index) => (
                <div className="binding-row" key={`${binding.secretRef}-${index}`}>
                  <label>Secret<select value={binding.secretRef} onChange={(event) => edit((next) => { next.secrets![index].secretRef = event.target.value; })}>
                    <option value="">Select secret</option>
                    {secrets.map((secret) => <option key={secret.id} value={secret.id}>{secret.name}</option>)}
                  </select></label>
                  <label className="grow">Mount path<input value={binding.mountPath} onChange={(event) => edit((next) => { next.secrets![index].mountPath = event.target.value; })} /></label>
                  <button className="icon-button remove" onClick={() => edit((next) => { next.secrets = next.secrets!.filter((_, itemIndex) => itemIndex !== index); })}>x</button>
                </div>
              ))}
            </fieldset>

            <fieldset>
              <div className="fieldset-heading">
                <legend>Skills</legend>
                <button className="text-button" onClick={() => edit((next) => {
                  const skill = skills[0];
                  next.skills = [...(next.skills ?? []), { name: skill?.name ?? "", version: skill?.version ?? "" }];
                })}>+ Add skill</button>
              </div>
              {skillBindings.map((binding, index) => (
                <div className="binding-row" key={`${binding.name}-${binding.version}-${index}`}>
                  <label className="grow">Skill<select
                    value={`${binding.name}::${binding.version}`}
                    onChange={(event) => {
                      const [name, version] = event.target.value.split("::");
                      edit((next) => { next.skills![index] = { name, version }; });
                    }}
                  >
                    <option value="::">Select skill</option>
                    {skills.map((skill) => <option key={skill.id} value={`${skill.name}::${skill.version}`}>{skill.name}@{skill.version}</option>)}
                  </select></label>
                  <button className="icon-button remove" onClick={() => edit((next) => { next.skills = next.skills!.filter((_, itemIndex) => itemIndex !== index); })}>x</button>
                </div>
              ))}
            </fieldset>

            <fieldset>
              <div className="fieldset-heading">
                <legend>MCP servers</legend>
                <button className="text-button" onClick={() => edit((next) => {
                  next.mcpServers = [...(next.mcpServers ?? []), {
                    serverRef: servers[0]?.id ?? "", tools: { allow: [], requireApproval: [] },
                  }];
                })}>+ Add MCP server</button>
              </div>
              {mcpBindings.map((binding, index) => (
                <div className="binding-row mcp-row" key={`${binding.serverRef}-${index}`}>
                  <label>Server<select value={binding.serverRef} onChange={(event) => edit((next) => { next.mcpServers![index].serverRef = event.target.value; })}>
                    <option value="">Select server</option>
                    {servers.map((server) => <option key={server.id} value={server.id}>{server.name}</option>)}
                  </select></label>
                  <label>Allowed tools<ListInput
                    separator=","
                    placeholder="search, read"
                    value={binding.tools.allow ?? []}
                    onChange={(allow) => edit((next) => { next.mcpServers![index].tools.allow = allow; })}
                  /></label>
                  <label>Require approval<ListInput
                    separator=","
                    placeholder="publish, delete"
                    value={binding.tools.requireApproval ?? []}
                    onChange={(requireApproval) => edit((next) => {
                      next.mcpServers![index].tools.requireApproval = requireApproval;
                    })}
                  /></label>
                  <button className="icon-button remove" onClick={() => edit((next) => { next.mcpServers = next.mcpServers!.filter((_, itemIndex) => itemIndex !== index); })}>x</button>
                </div>
              ))}
            </fieldset>

            <fieldset>
              <legend>Policy</legend>
              <div className="form-grid two">
                <label className="span-two">Network egress allowlist<ListInput
                  separator=","
                  placeholder="api.example.com, docs.example.com"
                  value={draft.network?.egressAllow ?? []}
                  onChange={(egressAllow) => edit((next) => { next.network = { egressAllow }; })}
                /></label>
                <label className="check-label"><input type="checkbox" checked={draft.collaboration.allowIntervention} onChange={(event) => edit((next) => { next.collaboration.allowIntervention = event.target.checked; })} />Allow human intervention</label>
                <label className="check-label"><input type="checkbox" checked={draft.collaboration.allowHandoff} onChange={(event) => edit((next) => { next.collaboration.allowHandoff = event.target.checked; })} />Allow controller handoff</label>
              </div>
            </fieldset>
          </div>
        )}

        {error && <div className="error-banner">{error}</div>}
        <div className="modal-actions sticky-actions">
          <button className="secondary" onClick={onClose}>Cancel</button>
          <button className="primary" disabled={busy || !workspaceId} onClick={async () => {
            clear();
            setBusy(true);
            try {
              const manifest = mode === "json" ? JSON.parse(jsonText) as AgentManifest : draft;
              await onPublished(manifest);
            } catch (value) {
              capture(value);
            } finally {
              setBusy(false);
            }
          }}>{busy ? "Publishing..." : "Publish version"}</button>
        </div>
      </section>
    </div>
  );
}

function AgentsPage({
  agents,
  onRegister,
}: {
  agents: AgentVersion[];
  onRegister: () => void;
}) {
  return (
    <section className="management-page">
      <div className="page-heading">
        <div>
          <p className="eyebrow">IMMUTABLE REGISTRY</p>
          <h1>Agent versions</h1>
          <p className="muted">Inspect runtime policy and publish new immutable versions.</p>
        </div>
        <button className="primary" onClick={onRegister}>Register agent</button>
      </div>
      {agents.length === 0 ? (
        <EmptyState title="No Agent versions" message="Publish an Agent Manifest to start a Session." />
      ) : (
        <div className="agent-card-grid">
          {agents.map((agent) => (
            <article className="agent-card" key={agent.id}>
              <div className="agent-card-heading">
                <div><strong>{agent.name}</strong><span>{agent.version}</span></div>
                <code>{agent.digest.slice(0, 12)}</code>
              </div>
              <dl>
                <dt>Image</dt><dd>{agent.manifest.runtime.image}</dd>
                <dt>Resources</dt>
                <dd>
                  {agent.manifest.runtime.resources.cpus} CPU · {agent.manifest.runtime.resources.memoryMB} MB ·
                  {" "}{agent.manifest.runtime.resources.pidsLimit} PIDs
                </dd>
                <dt>Models</dt><dd>{agent.manifest.models?.length ?? 0}</dd>
                <dt>MCP</dt><dd>{agent.manifest.mcpServers?.length ?? 0}</dd>
                <dt>Skills</dt><dd>{agent.manifest.skills?.length ?? 0}</dd>
                <dt>Secrets</dt><dd>{agent.manifest.secrets?.length ?? 0}</dd>
              </dl>
              <div className="policy-chips">
                <span>{agent.manifest.collaboration.allowIntervention ? "Intervention" : "No intervention"}</span>
                <span>{agent.manifest.collaboration.allowHandoff ? "Handoff" : "No handoff"}</span>
              </div>
              <details>
                <summary>View Manifest JSON</summary>
                <pre>{JSON.stringify(agent.manifest, null, 2)}</pre>
              </details>
            </article>
          ))}
        </div>
      )}
    </section>
  );
}

function TeamPage({
  organization,
}: {
  organization: Organization;
}) {
  const [members, setMembers] = useState<OrganizationMember[]>([]);
  const [busy, setBusy] = useState(false);
  const [inviteUrl, setInviteUrl] = useState("");
  const [copied, setCopied] = useState(false);
  const { error, clear, capture } = useAsyncError();
  const canInvite = organization.role === "owner" || organization.role === "admin";

  const refresh = useCallback(async () => {
    try {
      const response = await api.organizationMembers(organization.id);
      setMembers(response.items ?? []);
    } catch (value) {
      capture(value);
    }
  }, [organization.id]);

  useEffect(() => void refresh(), [refresh]);

  return (
    <section className="management-page">
      <div className="page-heading">
        <div>
          <p className="eyebrow">ORGANIZATION ACCESS</p>
          <h1>Team</h1>
          <p className="muted">Invite collaborators and see who can control shared Sessions.</p>
        </div>
      </div>
      <div className="team-layout">
        <section className="management-card">
          <div className="section-heading compact-heading">
            <h3>Members</h3><button className="text-button" onClick={() => void refresh()}>Refresh</button>
          </div>
          <div className="member-list">
            {members.map((member) => (
              <div key={member.userId}>
                <span className="avatar">{member.name.slice(0, 1).toUpperCase()}</span>
                <span><strong>{member.name}</strong><small>{member.email}</small></span>
                <span className="role-badge">{member.role}</span>
              </div>
            ))}
          </div>
        </section>
        <section className="management-card">
          <p className="eyebrow">INVITE MEMBER</p>
          <h3>Create a 72-hour invitation</h3>
          {!canInvite ? (
            <p className="muted">Only owners and administrators can create invitations.</p>
          ) : (
            <form onSubmit={async (event) => {
              event.preventDefault();
              clear();
              setBusy(true);
              setCopied(false);
              const data = new FormData(event.currentTarget);
              try {
                const response = await api.invite(
                  organization.id,
                  String(data.get("email")),
                  String(data.get("role")),
                );
                setInviteUrl(response.acceptUrl);
                event.currentTarget.reset();
              } catch (value) {
                capture(value);
              } finally {
                setBusy(false);
              }
            }}>
              <input name="email" required type="email" placeholder="teammate@example.com" />
              <select name="role" defaultValue="member">
                <option value="admin">Administrator</option>
                <option value="member">Member</option>
                <option value="viewer">Viewer</option>
              </select>
              <button className="primary wide" disabled={busy}>{busy ? "Creating…" : "Create invitation"}</button>
            </form>
          )}
          {inviteUrl && (
            <div className="invite-result">
              <label>Invitation URL<input readOnly value={inviteUrl} /></label>
              <button className="secondary wide" onClick={async () => {
                await navigator.clipboard.writeText(inviteUrl);
                setCopied(true);
              }}>{copied ? "Copied" : "Copy invitation URL"}</button>
            </div>
          )}
          {error && <div className="error-banner">{error}</div>}
        </section>
      </div>
    </section>
  );
}

function AuditPage({ organization }: { organization: Organization }) {
  const [items, setItems] = useState<AuditEntry[]>([]);
  const [loading, setLoading] = useState(true);
  const { error, capture } = useAsyncError();
  const canView = organization.role === "owner" || organization.role === "admin";

  const refresh = useCallback(async () => {
    setLoading(true);
    try {
      const response = await api.audit(organization.id);
      setItems(response.items ?? []);
    } catch (value) {
      capture(value);
    } finally {
      setLoading(false);
    }
  }, [organization.id]);

  useEffect(() => {
    if (canView) void refresh();
    else setLoading(false);
  }, [canView, refresh]);

  return (
    <section className="management-page">
      <div className="page-heading">
        <div>
          <p className="eyebrow">SECURITY HISTORY</p>
          <h1>Audit log</h1>
          <p className="muted">Administrative changes recorded by the control plane.</p>
        </div>
        {canView && <button className="secondary" onClick={() => void refresh()}>Refresh</button>}
      </div>
      {!canView ? (
        <EmptyState title="Administrator access required" message="Audit records are visible to organization owners and administrators." />
      ) : loading ? (
        <div className="loading-inline">Loading audit records…</div>
      ) : items.length === 0 ? (
        <EmptyState title="No audit records" message="Administrative actions will appear here." />
      ) : (
        <div className="audit-table">
          {items.map((item) => (
            <article key={item.id}>
              <time>{new Date(item.occurredAt).toLocaleString()}</time>
              <div><strong>{item.action}</strong><small>{item.targetType} · {item.targetId.slice(0, 12)}</small></div>
              <span>{item.actorName || item.actorId.slice(0, 8)}</span>
              <details><summary>Metadata</summary><pre>{JSON.stringify(item.metadata, null, 2)}</pre></details>
            </article>
          ))}
        </div>
      )}
      {error && <div className="error-banner">{error}</div>}
    </section>
  );
}

function Dashboard({ user, onLogout }: { user: User; onLogout: () => void }) {
  const [view, setView] = useState<"sessions" | "agents" | "team" | "audit">("sessions");
  const [organizations, setOrganizations] = useState<Organization[]>([]);
  const [organizationId, setOrganizationId] = useState("");
  const [workspaces, setWorkspaces] = useState<Workspace[]>([]);
  const [workspaceId, setWorkspaceId] = useState("");
  const [agents, setAgents] = useState<AgentVersion[]>([]);
  const [sessions, setSessions] = useState<Session[]>([]);
  const [selectedSession, setSelectedSession] = useState("");
  const [showManifest, setShowManifest] = useState(false);
  const [showExtensions, setShowExtensions] = useState(false);
  const [manifestText, setManifestText] = useState(JSON.stringify(sampleManifest, null, 2));
  const [topic, setTopic] = useState("collaborative agent runtimes");
  const { error, capture, clear } = useAsyncError();

  const organization = organizations.find((item) => item.id === organizationId);
  const workspace = workspaces.find((item) => item.id === workspaceId);

  const loadOrganizations = useCallback(async () => {
    try {
      const response = await api.organizations();
      setOrganizations(response.items ?? []);
      setOrganizationId((current) => current || response.items?.[0]?.id || "");
    } catch (value) {
      capture(value);
    }
  }, []);

  useEffect(() => void loadOrganizations(), [loadOrganizations]);
  useEffect(() => {
    if (!organizationId) {
      setWorkspaces([]);
      setWorkspaceId("");
      return;
    }
    void api.workspaces(organizationId).then((response) => {
      setWorkspaces(response.items ?? []);
      setWorkspaceId((current) =>
        response.items?.some((item) => item.id === current) ? current : response.items?.[0]?.id || "",
      );
    }).catch(capture);
  }, [organizationId]);
  const refreshWorkspace = useCallback(async () => {
    if (!organizationId || !workspaceId) return;
    try {
      const [agentResponse, sessionResponse] = await Promise.all([
        api.agents(organizationId, workspaceId),
        api.sessions(organizationId, workspaceId),
      ]);
      setAgents(agentResponse.items ?? []);
      setSessions(sessionResponse.items ?? []);
    } catch (value) {
      capture(value);
    }
  }, [organizationId, workspaceId]);
  useEffect(() => void refreshWorkspace(), [refreshWorkspace]);

  const activeCount = useMemo(
    () => sessions.filter((session) => !["succeeded", "failed", "cancelled"].includes(session.state)).length,
    [sessions],
  );

  if (selectedSession) {
    return (
      <SessionView
        sessionId={selectedSession}
        currentUserId={user.id}
        organizationRole={organization?.role}
        agentVersions={agents}
        onFork={(sessionId) => setSelectedSession(sessionId)}
        onBack={() => { setSelectedSession(""); void refreshWorkspace(); }}
      />
    );
  }

  return (
    <div className="app-shell">
      <aside className="sidebar">
        <div className="brand-row"><div className="brand-mark small">M</div><strong>Multiplayer</strong></div>
        <nav>
          <button className={`nav-item ${view === "sessions" ? "active" : ""}`} onClick={() => setView("sessions")}><span>◇</span> Sessions</button>
          <button className={`nav-item ${view === "agents" ? "active" : ""}`} onClick={() => setView("agents")}><span>⬡</span> Agents <em>{agents.length}</em></button>
          <button className={`nav-item ${view === "team" ? "active" : ""}`} onClick={() => setView("team")}><span>◎</span> Team</button>
          <button className="nav-item" onClick={() => setShowExtensions(true)}><span>+</span> Extensions</button>
          <button className={`nav-item ${view === "audit" ? "active" : ""}`} onClick={() => setView("audit")}><span>◌</span> Audit log</button>
        </nav>
        <div className="sidebar-bottom">
          <div className="user-card">
            <div className="avatar">{user.name.slice(0, 1).toUpperCase()}</div>
            <div><strong>{user.name}</strong><span>{user.email}</span></div>
          </div>
          <button className="text-button left" onClick={onLogout}>Sign out</button>
        </div>
      </aside>
      <main className="content">
        <header className="topbar">
          <div className="selectors">
            <select value={organizationId} onChange={(event) => setOrganizationId(event.target.value)}>
              <option value="">Select organization</option>
              {organizations.map((item) => <option key={item.id} value={item.id}>{item.name}</option>)}
            </select>
            <span>/</span>
            <select value={workspaceId} onChange={(event) => setWorkspaceId(event.target.value)}>
              <option value="">Select workspace</option>
              {workspaces.map((item) => <option key={item.id} value={item.id}>{item.name}</option>)}
            </select>
          </div>
          <div className="top-actions">
            <span className="runtime-health"><i /> Runtime connected</span>
            {(view === "sessions" || view === "agents") && (
              <button className="secondary" onClick={() => setShowManifest(true)}>Register agent</button>
            )}
          </div>
        </header>

        {organizations.length === 0 ? (
          <EmptyState
            title="Create your first organization"
            message="Organizations isolate teams, workspaces, agents, credentials, and session history."
            action={<CreateInline placeholder="Acme Engineering" label="Create organization" onCreate={async (name) => {
              const created = await api.createOrganization({ name });
              await loadOrganizations();
              setOrganizationId(created.id);
            }} />}
          />
        ) : workspaces.length === 0 ? (
          <EmptyState
            title={`Set up ${organization?.name ?? "your organization"}`}
            message="A workspace groups agent versions, extensions, policies, and shared sessions."
            action={<CreateInline placeholder="Platform team" label="Create workspace" onCreate={async (name) => {
              const created = await api.createWorkspace(organizationId, { name });
              const response = await api.workspaces(organizationId);
              setWorkspaces(response.items);
              setWorkspaceId(created.id);
            }} />}
          />
        ) : view === "agents" ? (
          <AgentsPage agents={agents} onRegister={() => setShowManifest(true)} />
        ) : view === "team" && organization ? (
          <TeamPage organization={organization} />
        ) : view === "audit" && organization ? (
          <AuditPage organization={organization} />
        ) : (
          <>
            <section className="hero-row">
              <div>
                <p className="eyebrow">{organization?.name} / {workspace?.name}</p>
                <h1>Agent sessions</h1>
                <p className="muted">Shared control for work that keeps running.</p>
              </div>
              <div className="metric-strip">
                <div><strong>{activeCount}</strong><span>Active</span></div>
                <div><strong>{sessions.length}</strong><span>Total</span></div>
                <div><strong>{agents.length}</strong><span>Agent versions</span></div>
              </div>
            </section>

            <section className="launch-card">
              <div>
                <p className="eyebrow">START A SESSION</p>
                <h3>Give an agent a goal</h3>
              </div>
              <select id="agent-version" defaultValue={agents[0]?.id ?? ""}>
                {agents.length === 0 && <option value="">Register an agent first</option>}
                {agents.map((agent) => <option key={agent.id} value={agent.id}>{agent.name} · {agent.version}</option>)}
              </select>
              <input value={topic} onChange={(event) => setTopic(event.target.value)} placeholder="Research topic" />
              <button
                className="primary"
                disabled={agents.length === 0}
                onClick={async () => {
                  clear();
                  const select = document.querySelector<HTMLSelectElement>("#agent-version");
                  try {
                    const session = await api.createSession(organizationId, workspaceId, {
                      agentVersionId: select?.value || agents[0].id,
                      input: { topic },
                    });
                    setSelectedSession(session.id);
                  } catch (value) {
                    capture(value);
                  }
                }}
              >
                Run agent <span>↗</span>
              </button>
            </section>

            <section className="session-list">
              <div className="section-heading"><h3>Recent sessions</h3><button className="text-button" onClick={() => void refreshWorkspace()}>Refresh</button></div>
              {sessions.length === 0 ? (
                <EmptyState title="No sessions yet" message="Register an agent and start a goal to see its event stream here." />
              ) : (
                sessions.map((session) => {
                  const agent = agents.find((item) => item.id === session.agentVersionId);
                  return (
                    <button className="session-row" key={session.id} onClick={() => setSelectedSession(session.id)}>
                      <span className={`state-dot ${session.state}`} />
                      <span className="session-name"><strong>{agent?.name ?? "Agent session"}</strong><small>{session.id}</small></span>
                      <span className="session-input">{String(session.input.topic ?? "Untitled task")}</span>
                      <span className={`status-pill ${session.state}`}>{session.state.replace("_", " ")}</span>
                      <time>{new Date(session.updatedAt).toLocaleString()}</time>
                      <span>→</span>
                    </button>
                  );
                })
              )}
            </section>
          </>
        )}
        {error && <div className="toast error-banner">{error}</div>}
      </main>

      {showManifest && (
        <AgentRegistrationModal
          organizationId={organizationId}
          workspaceId={workspaceId}
          initialText={manifestText}
          onClose={() => setShowManifest(false)}
          onPublished={async (manifest) => {
            await api.createAgent(organizationId, workspaceId, manifest);
            setManifestText(JSON.stringify(manifest, null, 2));
            setShowManifest(false);
            await refreshWorkspace();
          }}
        />
      )}
      {showExtensions && organizationId && (
        <ExtensionSettings organizationId={organizationId} onClose={() => setShowExtensions(false)} />
      )}
    </div>
  );
}

export function App() {
  const [user, setUser] = useState<User | null | undefined>(undefined);
  const invitationToken = new URLSearchParams(window.location.search).get("token");
  useEffect(() => {
    void api.me().then((response) => setUser(response.user)).catch(() => setUser(null));
  }, []);
  if (invitationToken && window.location.pathname === "/accept-invitation") {
    return <AcceptInvitation token={invitationToken} onAccepted={setUser} />;
  }
  if (user === undefined) return <div className="loading-screen"><div className="brand-mark">M</div>Loading workspace…</div>;
  if (!user) return <Auth onAuthenticated={setUser} />;
  return <Dashboard user={user} onLogout={async () => { await api.logout(); setUser(null); }} />;
}
