import { afterEach, describe, expect, it, vi } from "vitest";
import { APIError, api } from "./api";

function mockFetch(response: Partial<Response> & { json?: () => Promise<unknown> }) {
  const fetchMock = vi.fn().mockResolvedValue({
    ok: true,
    status: 200,
    json: async () => ({}),
    ...response,
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

function lastCall(fetchMock: ReturnType<typeof vi.fn>) {
  const [url, init] = fetchMock.mock.calls.at(-1) as [string, RequestInit];
  return { url, init, headers: (init.headers ?? {}) as Record<string, string> };
}

afterEach(() => vi.unstubAllGlobals());

describe("request", () => {
  it("prefixes the versioned API path and sends session cookies", async () => {
    const fetchMock = mockFetch({ json: async () => ({ items: [] }) });
    await api.organizations();
    const { url, init } = lastCall(fetchMock);
    expect(url).toBe("/api/v1/organizations");
    expect(init.credentials).toBe("include");
  });

  it("sets a JSON content type only when there is a body", async () => {
    const fetchMock = mockFetch({});
    await api.login({ email: "a@example.test", password: "correct-horse-battery" });
    expect(lastCall(fetchMock).headers["Content-Type"]).toBe("application/json");

    await api.logout();
    expect(lastCall(fetchMock).headers["Content-Type"]).toBeUndefined();
  });

  it("surfaces the server error code and message on the thrown APIError", async () => {
    mockFetch({
      ok: false,
      status: 409,
      json: async () => ({ error: { code: "version_conflict", message: "Session moved on." } }),
    });
    const error = await api.session("s-1").catch((value) => value);
    expect(error).toBeInstanceOf(APIError);
    expect(error.status).toBe(409);
    expect(error.code).toBe("version_conflict");
    expect(error.message).toBe("Session moved on.");
  });

  it("keeps the HTTP status when a proxy returns a non-JSON error body", async () => {
    mockFetch({
      ok: false,
      status: 502,
      json: async () => {
        throw new SyntaxError("Unexpected token < in JSON");
      },
    });
    const error = await api.session("s-1").catch((value) => value);
    expect(error).toBeInstanceOf(APIError);
    expect(error.status).toBe(502);
    expect(error.code).toBeUndefined();
    expect(error.message).toBe("Request failed with status 502");
  });

  it("does not try to parse a body out of 204 responses", async () => {
    const json = vi.fn();
    mockFetch({ status: 204, json });
    await expect(api.logout()).resolves.toBeUndefined();
    expect(json).not.toHaveBeenCalled();
  });
});

describe("mutating calls", () => {
  it("attaches an idempotency key to commands, approvals, and handoff", async () => {
    const fetchMock = mockFetch({});

    await api.command("s-1", { type: "pause", expectedVersion: 3 });
    expect(lastCall(fetchMock).headers["Idempotency-Key"]).toBeTruthy();

    await api.resolveApproval("a-1", "approved");
    expect(lastCall(fetchMock).headers["Idempotency-Key"]).toBeTruthy();

    await api.handoff("s-1", "u-2", 4);
    expect(lastCall(fetchMock).headers["Idempotency-Key"]).toBeTruthy();
  });

  it("always sends a command payload object so the server never sees null", async () => {
    const fetchMock = mockFetch({});
    await api.command("s-1", { type: "resume", expectedVersion: 7 });
    expect(JSON.parse(String(lastCall(fetchMock).init.body))).toEqual({
      type: "resume",
      expectedVersion: 7,
      payload: {},
    });
  });

  it("escapes binding names and invitation tokens that need encoding", async () => {
    const fetchMock = mockFetch({});

    await api.switchSessionModel("s-1", "primary/fast", { providerId: "p-1", model: "m" });
    expect(lastCall(fetchMock).url).toBe("/api/v1/sessions/s-1/models/primary%2Ffast");

    await api.acceptInvitation("tok/en+value", {
      email: "a@example.test",
      name: "A",
      password: "correct-horse-battery",
    });
    expect(lastCall(fetchMock).url).toBe("/api/v1/invitations/tok%2Fen%2Bvalue/accept");
  });

  it("defaults the MCP server environment so registration never omits it", async () => {
    const fetchMock = mockFetch({});
    await api.createMCPServer("o-1", {
      name: "search",
      transport: "streamable-http",
      endpoint: "https://mcp.example.test/mcp",
    });
    expect(JSON.parse(String(lastCall(fetchMock).init.body))).toEqual({
      name: "search",
      transport: "streamable-http",
      endpoint: "https://mcp.example.test/mcp",
      environment: {},
    });
  });
});
