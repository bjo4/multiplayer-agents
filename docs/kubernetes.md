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

## What Kubernetes cannot do

The worker asks the runtime what it supports rather than assuming, so these are
refused visibly instead of hanging.

**Pause and resume.** There is no API to freeze a running Pod; Docker uses the
cgroup freezer. A pause request against a Kubernetes Session returns it to
`running` with a message saying so, rather than leaving it stuck in `pausing`.

**stdio MCP servers.** Executing one needs an attached stdin and stdout on a
throwaway workload, which means the attach subresource. Streamable HTTP and SSE
MCP servers work normally; a stdio call fails with a clear message.

**Checkpoints above 900 KB.** They travel in a per-Session Secret, which
Kubernetes caps at 1 MB. Docker streams them through an init container's stdin
and has no such limit. An oversized checkpoint is refused at Start rather than
failing partway through.

## RBAC

The worker needs, in its runtime namespace:

```yaml
rules:
  - apiGroups: [""]
    resources: ["pods", "secrets"]
    verbs: ["create", "get", "list", "delete"]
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
read-only, restoring a checkpoint into the workspace, refusing an oversized one,
stopping a running Session, and writing the egress policy idempotently. The
secret and checkpoint cases assert from inside the container, so a mount that
silently did not arrive fails the test.

The end-to-end suite still runs against Docker only. Wiring a full Agent Session
through a cluster needs the Control Plane reachable from Agent pods, which is a
deployment topology rather than a runtime concern.
