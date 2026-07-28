# Gateways and extensions

## Secret Store

Organization owners and administrators can store credentials through the Web
Console or `/api/v1/organizations/{organizationId}/secrets`. Values are
encrypted with AES-256-GCM and tenant/id associated data. List responses expose
metadata only.

Set `SECRET_ENCRYPTION_KEY` to exactly 32 random bytes encoded as unpadded
base64. Back it up independently from PostgreSQL. Rotating this key requires a
decrypt/re-encrypt migration; replacing it directly makes existing values
unreadable.

Manifest secret bindings use a Secret ID and a canonical mount path:

```json
{
  "secretRef": "0fb4d6a1-...",
  "mountPath": "/run/secrets/agent-platform/service-token"
}
```

The trusted worker receives a secret only after claiming its Session. It writes
the value over stdin into a per-session Docker volume using an isolated init
container, mounts the volume read-only, and removes it during cleanup. Secret
values are not placed in environment variables or Docker command arguments.

## Model Gateway

Register an OpenAI-compatible provider with its `/v1` base URL and Secret ID.
Bind its returned provider ID in an Agent Manifest:

```json
{
  "name": "primary",
  "providerRef": "597e871a-...",
  "model": "gpt-example",
  "mode": "gateway"
}
```

The Python SDK calls:

```python
response = await session.model_completion(
    "primary",
    [{"role": "user", "content": "Summarize the evidence."}],
    temperature=0.2,
)
```

The control plane authenticates the Session token, verifies the immutable
Manifest binding, overwrites any caller-provided `model`, decrypts the provider
credential, and forwards the request. Completion status and latency are added
to the Session event timeline; response content is returned directly and is
not persisted by the gateway.

The Web Console queries the Provider's OpenAI-compatible `GET /models` route
through the control plane. Provider credentials never reach the browser.
Catalog results are suggestions rather than a hard allowlist, so users may
enter a model identifier when a compatible Provider does not enumerate it.

### Runtime model switching

Each Manifest model binding is an immutable default and authorization slot.
While a Session is active, a member with write access can assign a different
organization Provider and model to that binding. The selection is stored in
`session_model_selections`, emits `model.selection.changed`, and takes effect
on the next Gateway request without restarting the Agent container.

The override changes neither the Agent version nor its optimistic-concurrency
version. Terminal Sessions expose their final selection read-only.

Provider base URLs are administrator-controlled network destinations. Hosted
deployments should enforce an outbound proxy and destination allowlist to
prevent server-side request forgery.

## MCP and Skill registries

MCP Server definitions and immutable Skill versions can be registered and
referenced from Manifests. Publishing rejects cross-tenant or missing
references.

The runtime executes `tools/call` against registered streamable HTTP servers.
An Agent can call an allowed tool through the Python SDK:

```python
result = await session.mcp_tool_call(
    server_ref,
    "search",
    {"query": "runtime recovery"},
)
```

Before forwarding the request, the control plane authenticates the Session,
verifies that `serverRef` is bound in the immutable Manifest, and enforces the
tool's exact-name or `*` allowlist. A tool listed in `requireApproval` creates
an `approval.requested` event and pauses the SDK call. After a user approves,
the durable `approval.result` command wakes the Agent and the SDK retries the
same call with the approval ID. Rejections fail without contacting the MCP
server.

Calls emit `mcp.tool.started`, `mcp.tool.completed`, or `mcp.tool.failed` into
the Session timeline. MCP response content is returned to the Agent and is not
persisted automatically. SSE and stdio MCP transports are not yet executed.
As with Provider URLs, hosted deployments should restrict administrator-defined
MCP endpoints through an outbound proxy and destination allowlist.
