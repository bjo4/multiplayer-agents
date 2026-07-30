# Agent Protocol v1

The runtime injects these variables into an Agent container:

- `AGENT_PLATFORM_SESSION_ID`
- `AGENT_PLATFORM_SESSION_INPUT`
- `AGENT_PLATFORM_AGENT_URL`
- `AGENT_PLATFORM_AGENT_TOKEN`

The Agent opens the WebSocket URL with `Authorization: Bearer <token>`. Query
string tokens are deliberately unsupported.

An outbound event uses this envelope:

```json
{
  "kind": "event",
  "clientEventId": "f2f0340b-...",
  "type": "agent.status.changed",
  "payload": { "phase": "research", "message": "Searching sources" }
}
```

The server persists the event, assigns its sequence, and returns an `ack`.
Repeating the same `clientEventId` returns the original event. Commands use
`{"kind":"command","command":{...}}`.

## Interactive command loop

Long-running Agents should keep reading commands until they reach a terminal
state. Human instructions can arrive while an Agent is working or while an
approval is pending:

```python
while True:
    command = await session.next_command()
    if command.type == "instruction":
        await respond_to(command.payload["content"])
    elif command.type == "approval.result":
        handle_approval(command.payload)
```

Supported control commands include `instruction`, `pause`, `resume`, `cancel`,
`handoff`, and `approval.result`. The corresponding human action and command
are persisted before live publication. On every Agent connection, the control
plane replays all unacknowledged commands in creation order.

After `next_command()` removes a command from the SDK queue, the SDK sends:

```json
{"kind":"command_ack","commandId":"7a059e2a-..."}
```

The acknowledgement is idempotent and persisted. A disconnect before ACK
causes the same command ID to be replayed; the SDK deduplicates commands already
present in its local queue.

The Python SDK automatically reconnects its WebSocket with exponential backoff.
Events that were sent but not acknowledged remain pending and are resent with
the same `clientEventId`, so the control plane returns the original persisted
event instead of creating a duplicate. Agent implementations should keep using
stable application-level IDs for side effects that happen outside this event
stream.

When an Agent emits `approval.requested` from its container, the runtime has
already committed the Session's `running` state. The control plane then moves
the Session to `waiting_approval`; resolving the approval returns it to
`running`. This ordering prevents a fast Agent from leaving a pending approval
attached to an incorrectly `running` Session.

## Runtime recovery

Every Docker host has a stable `RUNNER_ID`; each Worker process has a unique
`workerId`. The Worker renews leases for its non-terminal Sessions. When a
replacement Worker on the same Runner finds an expired lease, it atomically
takes ownership and inspects the existing container:

- running or paused containers are monitored in place;
- prepared containers are started and monitored;
- missing containers cause the Session to be safely requeued;
- exited containers are reconciled to a terminal Session state.

Recovery never transfers a Docker container to a different Runner host.

A Worker that receives `SIGINT` or `SIGTERM` is shutting down, not timing the
Agent out. It leaves the Agent container running and the Session non-terminal
so the replacement Worker can adopt it once the lease expires. Only the
Manifest's `runtime.timeoutSeconds` elapsing causes a Worker to stop the
container and fail the Session.

## Model Gateway

The runtime also injects `AGENT_PLATFORM_MODEL_URL`. The Python SDK's
`model_completion(binding, messages, **parameters)` method calls a model
binding declared in the immutable Agent Manifest. The control plane applies
the current Session model selection, adds the Provider credential, and proxies
an OpenAI-compatible non-streaming chat-completion request. Provider
credentials are never exposed to the Agent.

## MCP tool calls

The Python SDK derives the MCP endpoint from `AGENT_PLATFORM_AGENT_URL`.
Its `mcp_tool_call(server_ref, tool_name, arguments)` method calls a
streamable HTTP, SSE, or stdio MCP server bound in the immutable Agent
Manifest. The control
plane enforces the tool allowlist and returns a precondition response when
human approval is required. The SDK waits for the matching durable
`approval.result`, preserves unrelated commands without acknowledging them
early, and retries only after approval. MCP credentials are not currently
attached by the Control Plane from the server's optional Secret reference and
are never exposed to the Agent. A stdio server runs in a throwaway container
started by the runtime worker that owns the Session.

Artifact and checkpoint bytes are uploaded over authenticated HTTP endpoints
adjacent to the WebSocket URL. The Python SDK implements this protocol and
should be preferred over hand-written clients.

## Checkpoint restore

A Session created with `parentSessionId` and `checkpointId` is a new child
Session; the parent remains immutable. Before dispatch, the control plane
validates checkpoint ownership and digest. The worker writes the content to
`/workspace/.agent-platform/checkpoint` and supplies these environment
variables:

- `AGENT_PLATFORM_CHECKPOINT_ID`
- `AGENT_PLATFORM_CHECKPOINT_PATH`
- `AGENT_PLATFORM_CHECKPOINT_FORMAT`
- `AGENT_PLATFORM_CHECKPOINT_SHA256`

Python Agents can call `session.restored_checkpoint()` to read the bytes. It
returns `None` for a Session that was not started from a checkpoint.

How the bytes arrive depends on the runtime. Docker streams them through an
init container; Kubernetes fetches them from
`GET /agent/v1/sessions/{sessionId}/checkpoint` with the Session's Agent token
and verifies the digest before the Agent starts. Either way the Agent sees the
same file at the same path.

## Runtime network egress

The worker configures standard `HTTP_PROXY`, `HTTPS_PROXY`, `http_proxy`, and
`https_proxy` variables with per-Session credentials. The control plane proxy
permits only destinations in the Agent Manifest's `network.egressAllow` list
and records `network.egress.completed`, `network.egress.opened`,
`network.egress.failed`, or `network.egress.denied` events. Agents should use
HTTP clients that honor the standard proxy environment variables.
