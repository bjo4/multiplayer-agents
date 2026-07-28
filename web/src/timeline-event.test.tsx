import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { TimelineEvent } from "./app";
import type { SessionEvent } from "./api";

function event(overrides: Partial<SessionEvent> = {}): SessionEvent {
  return {
    eventId: "e-1",
    sessionId: "s-1",
    sequence: 7,
    type: "agent.message.created",
    occurredAt: "2026-07-27T10:00:00Z",
    actor: { type: "agent" },
    payload: {},
    ...overrides,
  };
}

function renderEvent(item: SessionEvent, approvalResolved = false) {
  const onApproval = vi.fn();
  render(
    <TimelineEvent event={item} onApproval={onApproval} approvalResolved={approvalResolved} />,
  );
  return onApproval;
}

describe("TimelineEvent", () => {
  it("renders the event type as a readable path and shows its sequence", () => {
    renderEvent(event({ type: "mcp.tool.started", sequence: 42 }));
    expect(screen.getByText("mcp / tool / started")).toBeInTheDocument();
    expect(screen.getByText("#42")).toBeInTheDocument();
  });

  it("prefers payload.message and falls back to payload.content", () => {
    renderEvent(event({ payload: { message: "From message" } }));
    expect(screen.getByText("From message")).toBeInTheDocument();

    renderEvent(event({ payload: { content: "From content" } }));
    expect(screen.getByText("From content")).toBeInTheDocument();
  });

  it("dumps the raw payload only when there is nothing human-readable to show", () => {
    const { container } = render(
      <TimelineEvent
        event={event({ payload: { phase: "research" } })}
        onApproval={vi.fn()}
        approvalResolved={false}
      />,
    );
    expect(container.querySelector("pre")?.textContent).toContain("research");
  });

  it("does not dump a raw payload when a message is present", () => {
    const { container } = render(
      <TimelineEvent
        event={event({ payload: { message: "Readable" } })}
        onApproval={vi.fn()}
        approvalResolved={false}
      />,
    );
    expect(container.querySelector("pre")).toBeNull();
  });

  describe("icons", () => {
    const cases: Array<[string, SessionEvent, string]> = [
      ["approval wins over everything", event({ type: "approval.requested" }), "!"],
      ["failed", event({ type: "network.egress.failed" }), "×"],
      ["completed wins over tool", event({ type: "mcp.tool.completed" }), "✓"],
      ["tool", event({ type: "mcp.tool.started" }), "↗"],
      ["human actor", event({ type: "human.instruction.created", actor: { type: "user" } }), "U"],
      ["agent actor", event({ type: "agent.message.created" }), "A"],
    ];

    for (const [name, item, icon] of cases) {
      it(name, () => {
        const { container } = render(
          <TimelineEvent event={item} onApproval={vi.fn()} approvalResolved={false} />,
        );
        expect(container.querySelector(".event-icon")?.textContent).toBe(icon);
      });
    }
  });

  describe("approval gate", () => {
    const pending = event({
      type: "approval.requested",
      payload: { approvalId: "a-1", message: "Publish the report?" },
    });

    it("offers approve and reject while the approval is unresolved", async () => {
      const onApproval = renderEvent(pending);
      await userEvent.click(screen.getByRole("button", { name: "Approve" }));
      expect(onApproval).toHaveBeenCalledWith("a-1", "approved");

      await userEvent.click(screen.getByRole("button", { name: "Reject" }));
      expect(onApproval).toHaveBeenCalledWith("a-1", "rejected");
    });

    it("hides the controls once the approval has been resolved", () => {
      renderEvent(pending, true);
      expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
      expect(screen.queryByRole("button", { name: "Reject" })).toBeNull();
    });

    it("hides the controls when the event carries no approval id", () => {
      renderEvent(event({ type: "approval.requested", payload: { message: "No id" } }));
      expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
    });
  });

  it("links artifact events to the authenticated download route", () => {
    renderEvent(
      event({
        type: "artifact.created",
        payload: {
          id: "art-1",
          name: "research-brief.md",
          contentType: "text/markdown",
          size: 2048,
        },
      }),
    );
    const link = screen.getByRole("link");
    expect(link).toHaveAttribute("href", "/api/v1/artifacts/art-1/content");
    expect(screen.getByText("research-brief.md")).toBeInTheDocument();
    expect(screen.getByText(/text\/markdown · 2048 bytes/)).toBeInTheDocument();
  });
});
