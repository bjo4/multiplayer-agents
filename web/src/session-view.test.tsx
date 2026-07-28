import { render, screen, waitFor } from "@testing-library/react";
import { act } from "react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { MockEventSource } from "./test-setup";
import type { AgentVersion, Session, SessionEvent } from "./api";

vi.mock("./api", async (importOriginal) => {
  const original = await importOriginal<typeof import("./api")>();
  return {
    ...original,
    api: {
      session: vi.fn(),
      organizationMembers: vi.fn(),
      checkpoints: vi.fn(),
      sessionModels: vi.fn(),
      modelProviders: vi.fn(),
      providerModels: vi.fn(),
      command: vi.fn(),
      resolveApproval: vi.fn(),
      handoff: vi.fn(),
      createSession: vi.fn(),
    },
  };
});

const { api } = await import("./api");
const { SessionView } = await import("./app");

const SESSION: Session = {
  id: "11111111-2222-3333-4444-555555555555",
  organizationId: "o-1",
  workspaceId: "w-1",
  agentVersionId: "av-1",
  controllerUserId: "u-1",
  state: "running",
  version: 5,
  input: { topic: "runtime recovery" },
  createdAt: "2026-07-27T10:00:00Z",
  updatedAt: "2026-07-27T10:00:00Z",
};

const AGENT: AgentVersion = {
  id: "av-1",
  name: "research-report",
  version: "0.1.0",
  digest: "sha256:abc",
  manifest: {
    apiVersion: "agent-platform.io/v1alpha1",
    kind: "Agent",
    metadata: { name: "research-report", version: "0.1.0" },
    runtime: {
      image: "example:local",
      timeoutSeconds: 900,
      resources: { cpus: 0.5, memoryMB: 256, pidsLimit: 64 },
    },
    collaboration: { allowIntervention: true, allowHandoff: true },
  },
};

function sessionEvent(overrides: Partial<SessionEvent>): SessionEvent {
  return {
    eventId: `e-${overrides.sequence}`,
    sessionId: SESSION.id,
    sequence: 1,
    type: "agent.message.created",
    occurredAt: "2026-07-27T10:00:00Z",
    actor: { type: "agent" },
    payload: {},
    ...overrides,
  };
}

async function renderSession(session: Partial<Session> = {}) {
  vi.mocked(api.session).mockResolvedValue({ ...SESSION, ...session });
  const view = render(
    <SessionView
      sessionId={SESSION.id}
      onBack={vi.fn()}
      currentUserId="u-1"
      organizationRole="owner"
      agentVersions={[AGENT]}
      onFork={vi.fn()}
    />,
  );
  await screen.findByText("LIVE SESSION");
  return { ...view, stream: MockEventSource.instances.at(-1)! };
}

function emit(stream: MockEventSource, event: SessionEvent) {
  act(() => stream.emit("session.event", event));
}

/**
 * The pending-approval banner. Scoped because an approval message also renders
 * in its own timeline card, so a document-wide text query is ambiguous.
 */
function banner() {
  return document.querySelector(".approval-notice");
}

beforeEach(() => {
  MockEventSource.instances.length = 0;
  vi.mocked(api.organizationMembers).mockResolvedValue({ items: [] });
  vi.mocked(api.checkpoints).mockResolvedValue({ items: [] });
  vi.mocked(api.sessionModels).mockResolvedValue({ items: [] });
  vi.mocked(api.modelProviders).mockResolvedValue({ items: [] });
});

describe("SessionView streaming", () => {
  it("subscribes from the beginning of the event log and closes on unmount", async () => {
    const { unmount, stream } = await renderSession();
    expect(stream.url).toBe(`/api/v1/sessions/${SESSION.id}/events?afterSequence=0`);
    unmount();
    expect(stream.closed).toBe(true);
  });

  it("reports connection state from the stream", async () => {
    const { stream } = await renderSession();
    expect(screen.getByText("Reconnecting")).toBeInTheDocument();
    act(() => stream.emit("open"));
    expect(screen.getByText("Live")).toBeInTheDocument();
    act(() => stream.emit("error"));
    expect(screen.getByText("Reconnecting")).toBeInTheDocument();
  });

  it("orders events by sequence even when they arrive out of order", async () => {
    const { container, stream } = await renderSession();
    emit(stream, sessionEvent({ sequence: 3, payload: { message: "third" } }));
    emit(stream, sessionEvent({ sequence: 1, payload: { message: "first" } }));
    emit(stream, sessionEvent({ sequence: 2, payload: { message: "second" } }));

    const messages = [...container.querySelectorAll(".event-message")].map((n) => n.textContent);
    expect(messages).toEqual(["first", "second", "third"]);
  });

  it("ignores a replayed event with a sequence it already holds", async () => {
    const { container, stream } = await renderSession();
    emit(stream, sessionEvent({ sequence: 1, payload: { message: "once" } }));
    emit(stream, sessionEvent({ sequence: 1, payload: { message: "duplicate" } }));

    expect(container.querySelectorAll(".event-card")).toHaveLength(1);
    expect(screen.getByText("once")).toBeInTheDocument();
  });

  it("re-reads the Session when a state-changing event arrives", async () => {
    const { stream } = await renderSession();
    const before = vi.mocked(api.session).mock.calls.length;

    emit(stream, sessionEvent({ sequence: 1, type: "agent.message.created" }));
    expect(vi.mocked(api.session).mock.calls.length).toBe(before);

    emit(stream, sessionEvent({ sequence: 2, type: "session.state.changed" }));
    await waitFor(() =>
      expect(vi.mocked(api.session).mock.calls.length).toBeGreaterThan(before),
    );
  });
});

describe("SessionView approval gate", () => {
  const requested = sessionEvent({
    sequence: 1,
    type: "approval.requested",
    payload: { approvalId: "a-1", message: "Publish the research brief?" },
  });

  it("raises a banner for the pending approval", async () => {
    const { stream } = await renderSession();
    emit(stream, requested);
    expect(banner()).toHaveTextContent("Publish the research brief?");
  });

  it("clears the banner once a matching resolution arrives", async () => {
    const { stream } = await renderSession();
    emit(stream, requested);
    emit(
      stream,
      sessionEvent({ sequence: 2, type: "approval.resolved", payload: { approvalId: "a-1" } }),
    );
    expect(banner()).toBeNull();
  });

  it("keeps the banner when an unrelated approval is resolved", async () => {
    const { stream } = await renderSession();
    emit(stream, requested);
    emit(
      stream,
      sessionEvent({ sequence: 2, type: "approval.resolved", payload: { approvalId: "other" } }),
    );
    expect(banner()).not.toBeNull();
  });

  it("surfaces the newest unresolved approval when several are outstanding", async () => {
    const { stream } = await renderSession();
    emit(stream, requested);
    emit(
      stream,
      sessionEvent({
        sequence: 2,
        type: "approval.requested",
        payload: { approvalId: "a-2", message: "Second decision?" },
      }),
    );
    expect(banner()).toHaveTextContent("Second decision?");
    expect(banner()).not.toHaveTextContent("Publish the research brief?");
  });

  it("resolves the approval and then re-reads the Session", async () => {
    vi.mocked(api.resolveApproval).mockResolvedValue(undefined);
    const { stream } = await renderSession();
    emit(stream, requested);

    await userEvent.click(screen.getAllByRole("button", { name: "Approve" })[0]);
    expect(api.resolveApproval).toHaveBeenCalledWith("a-1", "approved");
    await waitFor(() => expect(vi.mocked(api.session).mock.calls.length).toBeGreaterThan(1));
  });
});

describe("SessionView runtime control", () => {
  it("sends the Session version so the server can reject a stale command", async () => {
    vi.mocked(api.command).mockResolvedValue({ session: { ...SESSION, version: 6, state: "pausing" } });
    await renderSession();

    await userEvent.click(screen.getByRole("button", { name: "Pause" }));
    expect(api.command).toHaveBeenCalledWith(SESSION.id, {
      type: "pause",
      expectedVersion: 5,
      payload: {},
    });
  });

  it("offers Resume rather than Pause for a paused Session", async () => {
    await renderSession({ state: "paused" });
    expect(screen.getByRole("button", { name: "Resume" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Pause" })).toBeNull();
  });

  it("withdraws runtime controls once the Session is terminal", async () => {
    await renderSession({ state: "succeeded" });
    for (const name of ["Pause", "Resume", "Cancel"]) {
      expect(screen.queryByRole("button", { name })).toBeNull();
    }
  });

  it("shows the conflict message and re-reads the Session when a command is rejected", async () => {
    const { APIError } = await import("./api");
    vi.mocked(api.command).mockRejectedValue(
      new APIError("Session moved on.", 409, "version_conflict"),
    );
    await renderSession();

    await userEvent.click(screen.getByRole("button", { name: "Pause" }));
    expect(await screen.findByText("Session moved on.")).toBeInTheDocument();
    await waitFor(() => expect(vi.mocked(api.session).mock.calls.length).toBeGreaterThan(1));
  });
});
