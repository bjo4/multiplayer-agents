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

### Transports

`streamable-http` servers answer a `tools/call` on the POST response itself.
`sse` servers use the HTTP+SSE transport: the Control Plane opens the event
stream, reads the message endpoint from the server's `endpoint` event, posts the
request there, and matches the reply by JSON-RPC id.

The advertised message endpoint is untrusted input. It is resolved against the
registered base URL and rejected unless the scheme and host match, so a
compromised server cannot redirect the Control Plane to another destination.

`stdio` servers run as a command inside a container on the runner host.
Registration therefore requires the `image` the `command` runs in:

```json
{
  "name": "documentation-tools",
  "transport": "stdio",
  "image": "example/mcp-docs:1.4.0",
  "command": ["mcp-docs", "--stdio"],
  "environment": {"DOCS_ROOT": "/srv/docs"}
}
```

The Control Plane authorizes the call but never spawns the process: it holds
every decrypted tenant secret, and arbitrary process execution does not belong
in that trust domain. The call is queued in PostgreSQL, claimed by the runtime
worker that already owns the Session's container, and answered back through the
same row, so any Control Plane instance can take either half. The stored
envelope is encrypted with the installation key because it carries the
decrypted MCP credential and the Session's Agent token.

Each call gets its own throwaway container, or Pod on the Kubernetes runtime,
where it is driven over the attach subresource. Tool calls can be individually
approved, so a process that outlived a call could carry side effects from an
approved call into a rejected one; a per-call container makes the approved call
the unit of isolation. The cost is container startup latency on every call.

The container is unprivileged, read-only, capability-dropped, and resource
capped (`MCP_STDIO_MEMORY_MB`, `MCP_STDIO_CPUS`, `MCP_STDIO_PIDS_LIMIT` on the
worker). It joins the internal runtime network with the calling Session's
egress proxy, so the Agent Manifest's `network.egressAllow` governs the tool
server exactly as it governs the Agent.

The worker performs the MCP `initialize` handshake before each `tools/call`, so
servers that refuse uninitialized calls work unchanged.

### Credentials

An MCP Server may carry an optional `secretId`. For the HTTP transports the
Control Plane decrypts it and sends it as `Authorization: Bearer <value>` on
both the event stream and the message post. For stdio it is delivered to the
tool container as the `MCP_CREDENTIAL` environment variable, never as a command
argument, so it does not appear in the runner's process list.

The value never enters the Agent container, exactly as with gateway-mode model
providers. A registered secret that cannot be read fails the call rather than
silently downgrading to an unauthenticated request.

The runtime executes `tools/call` against all three registered transports.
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
persisted automatically.
As with Provider URLs, hosted deployments should restrict administrator-defined
MCP endpoints through an outbound proxy and destination allowlist.
