# Helm chart

Deploys the platform onto Kubernetes: Control Plane, runtime worker, and web
console, with the runtime worker configured to run Agent Sessions as Pods. No
Docker socket is mounted anywhere.

```bash
helm install agent-platform deploy/helm/agent-platform \
  -n agent-platform --create-namespace \
  --set secrets.secretEncryptionKey="$(openssl rand -base64 32 | tr -d '=')" \
  --set secrets.workerToken="$(openssl rand -hex 24)" \
  --set postgresql.password="$(openssl rand -hex 16)" \
  --set objectStore.secretKey="$(openssl rand -hex 16)" \
  --set publicURL=https://agents.example.com \
  --set cookieSecure=true
```

The chart refuses to render without those secrets rather than generating them,
because Helm would regenerate them on every upgrade and a rotated
`secretEncryptionKey` makes every stored Secret Store value unreadable. Supply
them explicitly, or point `secrets.existingSecret` at a Secret you manage.

**Back up `secretEncryptionKey` separately from PostgreSQL.** It is the only
thing that can decrypt Provider credentials, MCP credentials, and Manifest
secret bindings.

## Bundled dependencies

`postgresql`, `nats`, and `objectStore` default to `bundled: true`: a
single-replica StatefulSet each, no backups, no tuning. They exist so
`helm install` gives something to evaluate.

Point at managed services for anything real. PostgreSQL holds every Session and
event; the object store holds every artifact and checkpoint.

```yaml
postgresql:
  bundled: false
  externalURL: postgres://user:password@db.example.com:5432/agent_platform
nats:
  bundled: false
  externalURL: nats://nats.example.com:4222
objectStore:
  bundled: false
  externalEndpoint: s3.example.com
  accessKey: ...
  secretKey: ...
```

NATS carries live events and commands. It is required for more than one Control
Plane replica: without it each replica falls back to an in-process broker and
updates stop crossing instances. See [high availability](../../docs/high-availability.md).

## What the worker gets

A ServiceAccount with a namespace-scoped Role over Pods, Secrets,
`pods/attach`, `pods/exec`, and NetworkPolicies in
`runtimeWorker.runtimeNamespace`. Nothing cluster-scoped.

`pods/attach` drives stdio MCP servers; `pods/exec` is how pause and resume
signal the Agent's processes, since Kubernetes has no cgroup freezer.

The Control Plane Pod label `app.kubernetes.io/name: agent-platform-control-plane`
is not cosmetic: the egress NetworkPolicy the worker writes selects Control Plane
Pods by it. Renaming it cuts Agent Pods off from the platform on a CNI that
enforces policy — a case `make e2e-policy` covers directly. See
[Kubernetes](../../docs/kubernetes.md) for what that policy does and does not
guarantee.

## Metrics

`metrics.enabled` is on by default. Both binaries serve `/metrics` on
`metrics.port` (9090), on a listener separate from the API — the API is
reachable by tenants and the registry is not something to hand them. The
Control Plane Service gains a `metrics` port, and the Worker gets a headless
Service so a scraper has a stable target for a Pod that otherwise takes no
inbound traffic. `metrics.podAnnotations` adds `prometheus.io/scrape`
annotations for setups that discover targets that way.

`metrics.enabled=false` removes the ports, the Service, and the annotations,
and passes an empty `METRICS_ADDRESS`, which closes the listener entirely.

The endpoint is unauthenticated. Do not route it through `web.ingress`. See
[Metrics](../../docs/observability.md) for what is exposed.

## Tracing

`tracing.otlpEndpoint` is empty by default, which disables tracing. Set it to an
OTLP/HTTP collector — `http://tempo.observability:4318` — and both workloads
export there, with `tracing.sampleRatio` as the head sampling probability. See
[Metrics and tracing](../../docs/observability.md).

## Ingress

`web.service` is a ClusterIP by default. Set `web.ingress.enabled=true`, or
front it with whatever the cluster already uses. `publicURL` must match the
address browsers actually reach, and `cookieSecure` must be true over https.

## Verifying a deployment

`make e2e-kubernetes` builds the images, loads them into a kind cluster,
installs the chart, and runs the end-to-end suite against it: model gateway,
human instruction, approval, artifact upload, all three MCP transports
including stdio over the attach subresource, checkpoint restore, egress policy,
handoff, and audit.

Three flows stay Compose-only because they drive Docker itself —
`durable_command_flow` detaches a container network and `recovery_flow` restarts
Compose services — and `oidc_flow` needs an identity provider configured at
install time.

CI runs this on the default branch and on demand rather than on every push,
since building a cluster and loading images costs several minutes.
