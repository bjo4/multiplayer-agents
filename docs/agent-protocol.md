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
`handoff`, and `approval.result`. The corresponding human action is persisted
as a Session event before the command is published. Command delivery itself is
currently live; durable command acknowledgement and replay is a subsequent
protocol milestone.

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

## Model Gateway

The runtime also injects `AGENT_PLATFORM_MODEL_URL`. The Python SDK's
`model_completion(binding, messages, **parameters)` method calls a model
binding declared in the immutable Agent Manifest. The control plane applies
the current Session model selection, adds the Provider credential, and proxies
an OpenAI-compatible non-streaming chat-completion request. Provider
credentials are never exposed to the Agent.

Artifact and checkpoint bytes are uploaded over authenticated HTTP endpoints
adjacent to the WebSocket URL. The Python SDK implements this protocol and
should be preferred over hand-written clients.
