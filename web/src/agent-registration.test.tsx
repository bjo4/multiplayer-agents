import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { AgentManifest } from "./api";

vi.mock("./api", async (importOriginal) => {
  const original = await importOriginal<typeof import("./api")>();
  return {
    ...original,
    api: {
      modelProviders: vi.fn(),
      secrets: vi.fn(),
      mcpServers: vi.fn(),
      skills: vi.fn(),
      providerModels: vi.fn(),
    },
  };
});

const { api } = await import("./api");
const { AgentRegistrationModal, sampleManifest } = await import("./app");

function renderModal(initial: AgentManifest = sampleManifest) {
  const onPublished = vi.fn().mockResolvedValue(undefined);
  const onClose = vi.fn();
  render(
    <AgentRegistrationModal
      organizationId="o-1"
      workspaceId="w-1"
      initialText={JSON.stringify(initial, null, 2)}
      onClose={onClose}
      onPublished={onPublished}
    />,
  );
  return { onPublished, onClose };
}

const jsonTab = () => screen.getByRole("button", { name: "JSON" });
const formTab = () => screen.getByRole("button", { name: "Guided form" });
const editor = () => screen.getByRole("textbox", { name: "" }) as HTMLTextAreaElement;
const codeEditor = () => document.querySelector<HTMLTextAreaElement>(".code-editor")!;

beforeEach(() => {
  for (const call of [api.modelProviders, api.secrets, api.mcpServers, api.skills]) {
    vi.mocked(call).mockResolvedValue({ items: [] } as never);
  }
});

describe("AgentRegistrationModal", () => {
  it("opens on the guided form seeded from the supplied manifest", () => {
    renderModal();
    expect(screen.getByLabelText(/agent name/i)).toHaveValue("research-report");
    expect(screen.getByLabelText(/container image/i)).toHaveValue(sampleManifest.runtime.image);
  });

  it("carries guided-form edits into the JSON view", async () => {
    renderModal();
    const name = screen.getByLabelText(/agent name/i);
    await userEvent.clear(name);
    await userEvent.type(name, "renamed-agent");

    await userEvent.click(jsonTab());
    expect(JSON.parse(codeEditor().value).metadata.name).toBe("renamed-agent");
  });

  it("carries JSON edits back into the guided form", async () => {
    renderModal();
    await userEvent.click(jsonTab());

    const edited = { ...sampleManifest, metadata: { name: "from-json", version: "9.9.9" } };
    await userEvent.clear(codeEditor());
    await userEvent.paste(JSON.stringify(edited, null, 2));

    await userEvent.click(formTab());
    expect(screen.getByLabelText(/agent name/i)).toHaveValue("from-json");
    expect(screen.getByLabelText(/^version/i)).toHaveValue("9.9.9");
  });

  it("refuses to leave the JSON view while the document is malformed", async () => {
    renderModal();
    await userEvent.click(jsonTab());

    await userEvent.clear(codeEditor());
    await userEvent.paste("{ not valid json");
    await userEvent.click(formTab());

    expect(
      screen.getByText("Fix the JSON syntax before switching to form mode."),
    ).toBeInTheDocument();
    // Still on the JSON tab, with the broken text preserved for repair.
    expect(codeEditor()).toHaveValue("{ not valid json");
    expect(screen.queryByLabelText(/agent name/i)).toBeNull();
  });

  it("publishes the parsed JSON document when the JSON view is active", async () => {
    const { onPublished } = renderModal();
    await userEvent.click(jsonTab());

    const edited = { ...sampleManifest, metadata: { name: "published", version: "2.0.0" } };
    await userEvent.clear(codeEditor());
    await userEvent.paste(JSON.stringify(edited));
    await userEvent.click(screen.getByRole("button", { name: "Publish version" }));

    expect(onPublished).toHaveBeenCalledWith(expect.objectContaining({
      metadata: { name: "published", version: "2.0.0" },
    }));
  });

  it("reports a malformed document instead of publishing it", async () => {
    const { onPublished } = renderModal();
    await userEvent.click(jsonTab());

    await userEvent.clear(codeEditor());
    await userEvent.paste("{ broken");
    await userEvent.click(screen.getByRole("button", { name: "Publish version" }));

    expect(onPublished).not.toHaveBeenCalled();
    expect(document.querySelector(".error-banner")).not.toBeNull();
  });

  // Regression: these fields used to bind straight to `array.join(", ")`, so
  // the separator was filtered away on the keystroke that produced it and a
  // second entry could never be typed — only pasted.
  it("accepts a comma-separated egress allowlist typed one character at a time", async () => {
    renderModal();
    const field = screen.getByLabelText(/network egress allowlist/i);
    await userEvent.type(field, "api.example.com, *.docs.example.com");

    expect(field).toHaveValue("api.example.com, *.docs.example.com");
    await userEvent.click(jsonTab());
    expect(JSON.parse(codeEditor().value).network.egressAllow).toEqual([
      "api.example.com",
      "*.docs.example.com",
    ]);
  });

  it("accepts typed commas in the MCP tool lists", async () => {
    const withServer: AgentManifest = {
      ...sampleManifest,
      mcpServers: [{ serverRef: "srv-1", tools: { allow: [], requireApproval: [] } }],
    };
    renderModal(withServer);

    await userEvent.type(screen.getByLabelText(/allowed tools/i), "search, read");
    await userEvent.type(screen.getByLabelText(/require approval/i), "publish, delete");

    await userEvent.click(jsonTab());
    expect(JSON.parse(codeEditor().value).mcpServers[0].tools).toEqual({
      allow: ["search", "read"],
      requireApproval: ["publish", "delete"],
    });
  });

  it("keeps newlines while the runtime command is being typed", async () => {
    renderModal();
    const field = screen.getByLabelText(/one argument per line/i);
    await userEvent.type(field, "python{Enter}-u{Enter}main.py");

    expect(field).toHaveValue("python\n-u\nmain.py");
    await userEvent.click(jsonTab());
    expect(JSON.parse(codeEditor().value).runtime.command).toEqual(["python", "-u", "main.py"]);
  });

  it("reflects a list edited in the JSON view back into the form field", async () => {
    renderModal();
    await userEvent.click(jsonTab());

    const edited = { ...sampleManifest, network: { egressAllow: ["a.example.com", "b.example.com"] } };
    await userEvent.clear(codeEditor());
    await userEvent.paste(JSON.stringify(edited, null, 2));
    await userEvent.click(formTab());

    expect(screen.getByLabelText(/network egress allowlist/i)).toHaveValue(
      "a.example.com, b.example.com",
    );
  });

  it("closes without publishing when cancelled", async () => {
    const { onClose, onPublished } = renderModal();
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(onClose).toHaveBeenCalled();
    expect(onPublished).not.toHaveBeenCalled();
  });
});
