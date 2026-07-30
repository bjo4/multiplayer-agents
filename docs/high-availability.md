# Running more than one Control Plane

Control Plane instances are interchangeable. They share PostgreSQL, NATS, and
the object store, and hold no request state of their own, so a request may land
on any instance and a replacement can take over without coordination.

## What makes that work

**Session state lives in PostgreSQL.** Runtime jobs are claimed with `FOR UPDATE
SKIP LOCKED`, so two instances handing out work to two workers cannot hand out
the same Session. State transitions take a row lock and check the optimistic
version, so a stale write loses rather than overwrites.

**Events and commands go through NATS.** A browser subscribed to the event
stream on one instance sees events published by another, and a human command
issued on one instance reaches the Agent WebSocket held by another. Both are
also persisted, so a dropped message is recovered by replay rather than lost:
events by `afterSequence`, commands by unacknowledged replay on reconnect.

**stdio MCP tool calls are queued in PostgreSQL.** The Control Plane authorizes
the call, but the runtime worker executes it, and workers only poll. The call is
therefore parked in `mcp_tool_calls` where any instance can hand it to the
claiming worker and any instance can record the result. Claiming uses `FOR
UPDATE SKIP LOCKED` for the same reason runtime jobs do.

That row holds ciphertext, not JSON: the request carries the decrypted MCP
credential and the Session's Agent token, and storing either in the clear would
undo the Secret Store. Rows are deleted once the answer is delivered, and a
sweep clears anything left behind by an instance that died mid-call.

**Sign-in state is not instance-bound.** Browser sessions live in PostgreSQL and
the OIDC login attempt lives in a cookie encrypted with the installation key, so
a login that starts on one instance can finish on another.

## Requirements

- `DATABASE_URL` must point every instance at the same PostgreSQL.
- `NATS_URL` must be set. Without it each instance falls back to an in-process
  broker and live updates stop crossing instances.
- `SECRET_ENCRYPTION_KEY` must be identical everywhere. Instances decrypt each
  other's queued tool calls and Secret Store entries.
- `OBJECT_STORE_ENDPOINT` must be shared. The local filesystem fallback is
  per-instance and artifacts would appear to vanish.

Workers are independent of all this. Each worker polls one Control Plane URL and
owns the Sessions it claimed; recovery still never moves a container between
Runner hosts.

## Load balancing

The bundled `web` container proxies to the Control Plane and resolves it per
request, so it follows replicas rather than pinning to whichever answered DNS
first. It is a convenience proxy, not a load balancer: a real deployment should
put one in front of the Control Plane with health checks against `/readyz`.

Sessions are not sticky and do not need to be. The one long-lived connection
that matters, the Agent WebSocket, reconnects on its own and replays whatever it
missed.

## Verifying it

The broker's cross-connection delivery is the property everything live depends
on, so it is asserted directly. Those tests need a NATS server and skip without
one; CI runs them against a service container.

```bash
docker run --rm -d -p 4222:4222 nats:2.11-alpine
NATS_URL=nats://localhost:4222 go test -race ./internal/broker/
```

They cover an event published on one connection arriving on another, the same
for commands, session and topic isolation, and the deliberate message loss when
a subscriber stops reading — a publisher must never block, which is why events
and commands are persisted and replayed rather than trusted to the broker.

`make e2e-ha` starts a second Control Plane over the same infrastructure and
points the runtime worker at it while Agents keep talking to the first. A stdio
MCP tool call is then submitted by one instance and claimed by the other, so it
can only complete if the queue is genuinely shared. The flow also checks that
both instances report the same Session version and the same event replay.

## Known limits

Scheduling is still one worker pool per Runner host with no bin-packing, and
there is no Kubernetes integration. The JWKS and OIDC discovery caches are
per-instance, which costs a little duplicate fetching and nothing else.
