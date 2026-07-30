# Running Agents on Kubernetes

The runtime worker executes Agent Sessions through a pluggable backend. Docker
is the default; Kubernetes runs each Session as a Pod instead. The Agent
Protocol, the Manifest, and everything the Control Plane does are identical
either way — only where the workload runs changes.

Select it with `RUNTIME_PROVIDER=kubernetes` on the worker.

| Variable | Meaning |
| --- | --- |
| `RUNTIME_PROVIDER` | `docker` (default) or `kubernetes` |
| `RUNTIME_NAMESPACE` | Namespace for Agent pods. Default `agent-platform-runtime` |
| `KUBERNETES_API_URL` | API server. Empty uses the in-cluster service account |
| `KUBERNETES_TOKEN` | Bearer token when running outside the cluster |
| `KUBERNETES_CA_CERT` | PEM CA bundle when running outside the cluster |
| `KUBERNETES_INSECURE_SKIP_VERIFY` | Local testing only; makes the connection interceptable |

The worker needs `create` on `pods`, `secrets`, `pods/attach`, `pods/exec`, and
`networkpolicies` in its runtime namespace. Nothing cluster-scoped.

In-cluster the worker reads its credentials from the projected service account
and needs no configuration beyond `RUNTIME_PROVIDER` and the namespace.

## Isolation

An Agent pod reproduces what the Docker runtime enforces: non-root with the
Manifest's uid and gid, read-only root filesystem, all capabilities dropped, no
privilege escalation, the default seccomp profile, Manifest CPU and memory
limits, `restartPolicy: Never`, and `activeDeadlineSeconds` from the Manifest
timeout so the cluster stops a runaway Agent even if no worker is watching.

It also sets `automountServiceAccountToken: false`. Without that an untrusted
Agent would be handed a credential for the cluster API, which is worse than
anything the Docker runtime exposes. `enableServiceLinks` is off for the same
reason at a smaller scale.

Outbound HTTP goes through the Session's authenticated egress proxy exactly as
under Docker, so the Manifest `network.egressAllow` list governs it.

## Network policy, and what it does not guarantee

The egress proxy is only a boundary if the Agent cannot route around it. Under
Docker that comes from an internal network with no route out. Under Kubernetes
it needs a NetworkPolicy, which the worker writes on start-up: Agent pods may
reach DNS and the Control Plane, nothing else.

**A NetworkPolicy is inert unless the cluster's CNI enforces it.** Calico,
Cilium, and Antrea do. Flannel and kind's kindnet do not — the object is
accepted and ignored, and Agent pods have unrestricted egress. Check your CNI
before treating the allowlist as a control on Kubernetes. Failing to write the
policy is logged and not fatal, because a cluster may withhold the permission
while the proxy still mediates the traffic that goes through it.

Enforcement is verified against Calico rather than assumed. `make e2e-policy`
builds a kind cluster with Calico in place of kindnet and asserts that a Pod
carrying the Session labels cannot open a connection to the internet, that it
can still reach the Control Plane, and that DNS still resolves.

Two details make those assertions mean something. The forbidden probe dials an
IP rather than a name, because an unresolvable name fails identically to a
blocked connection — that alone would let the test pass with no policy at all.
And every case runs an unlabelled Pod through the same probe first: if the
cluster simply has no route out, the test says so instead of reporting success.

## stdio MCP servers

Each call runs in its own throwaway Pod, created with stdin open and driven over
the attach subresource: the worker writes the MCP `initialize` handshake and the
`tools/call` to the container's stdin and reads the answer from its stdout,
matching by JSON-RPC id. The Pod is deleted afterwards, so as under Docker no
state crosses an approval boundary.

The stream uses the WebSocket channel protocol (`v5.channel.k8s.io`, falling
back to `v4`), which the apiserver has offered far longer than the SPDY
transport kubectl historically used and which needs nothing beyond the WebSocket
dependency already present.

Tool Pods carry the session labels, so the egress NetworkPolicy covers them, and
they run with the calling Session's egress proxy. The bound Secret arrives as
`MCP_CREDENTIAL` in the environment, never on the command line. The image's own
user applies, matching the Docker runtime: the Manifest describes Agents, not
MCP servers, so there is no declared user to impose.

This needs `create` on `pods/attach` in the runtime namespace.

## Pause and resume

Kubernetes has no equivalent of Docker's cgroup freezer, so a pause is signalled
instead: `SIGSTOP` to every process in the Agent container's PID namespace,
`SIGCONT` to resume. From the Agent's point of view that is what a freeze
amounts to.

The signalling walks `/proc` rather than using `kill -1`, so the helper shell
does not stop itself before it has finished with the rest. It needs `create` on
`pods/exec`, and it needs the Agent image to have a shell and `/proc` — a
distroless image cannot be paused this way. A pause that fails is reported
rather than leaving the Session stuck in `pausing`.

## Checkpoints

A restored checkpoint is fetched by an init container from
`GET /agent/v1/sessions/{id}/checkpoint`, authenticated with the Session's own
Agent token, and its SHA-256 is re-checked before the Agent starts so a
truncated transfer fails the Pod rather than handing over a partial file.

Carrying the bytes in a per-Session Secret would cap them at Kubernetes' 1 MB
object limit. The endpoint exposes nothing new: the same bytes are mounted into
the Agent's workspace either way, and it serves only the one checkpoint the
Session was created from.

The init container image is `busybox:1.37` by default and needs a shell, `wget`,
and `sha256sum`.

## RBAC

The worker needs, in its runtime namespace:

```yaml
rules:
  - apiGroups: [""]
    resources: ["pods", "secrets"]
    verbs: ["create", "get", "list", "delete"]
  - apiGroups: [""]
    resources: ["pods/attach", "pods/exec"]
    verbs: ["create", "get"]
  - apiGroups: ["networking.k8s.io"]
    resources: ["networkpolicies"]
    verbs: ["create", "get", "list"]
```

Nothing cluster-scoped. The worker only ever touches its own namespace.

## Verifying it

The provider's Pod construction is unit tested. Its lifecycle is covered by
integration tests that need a real API server and skip without one:

```bash
kind create cluster --name agent-platform
kubectl apply -f docs/examples/kubernetes-rbac.yaml
KUBERNETES_API_URL=$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}') \
KUBERNETES_TOKEN=$(kubectl -n agent-platform-runtime create token agent-platform-worker) \
KUBERNETES_CA_CERT="$(kubectl config view --minify --raw \
  -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d)" \
go test ./internal/worker -run Integration -v
```

Those cover starting a Session to completion, reporting a non-zero exit,
distinguishing a missing workload from a failed one, mounting Session secrets
read-only, stopping a running Session, writing the egress policy idempotently,
running a stdio MCP tool through attach, and pausing and resuming an Agent —
that last one by watching a counter inside the container stop and start again,
so a pause that reported success without freezing anything would fail. The secret and checkpoint cases assert from
inside the container, so a mount that silently did not arrive fails the test.

The stdio case uses the same fixture server as the Docker end-to-end suite,
which refuses `tools/call` before `initialize`; a result therefore proves the
handshake actually happened over the attach stream rather than being stubbed.
Load it into the cluster first:

```bash
docker compose --profile e2e-images build stdio-mcp-server
kind load docker-image multiplayer-agent-platform/stdio-mcp-server:local --name agent-platform
```

The end-to-end suite also runs against a cluster. `make e2e-kubernetes` deploys
the platform with the Helm chart and drives the same flows through it, so Agent
Sessions genuinely run as Pods and reach the Control Plane as an in-cluster
Service. Three flows stay Compose-only because they drive Docker itself or need
an identity provider configured at install time; see
[the chart README](../deploy/helm/README.md).
