# Threat model

## Trust boundaries

The control plane and runtime worker are trusted. Agent images, session input,
MCP responses, and generated files are untrusted. Only the runtime worker may
access the Docker daemon.

Agent containers use a read-only root filesystem, non-root identity, dropped
Linux capabilities, `no-new-privileges`, resource limits, a dedicated volume,
and an internal Docker network. They do not receive the Docker socket.

Federated sign-in trusts the identity provider named by `OIDC_ISSUER` and
nothing else. ID token signatures are verified against the provider's JWKS
before any claim is read, and only asymmetric algorithms are accepted: honouring
`none` or an HMAC algorithm would let anyone with the public key mint a token.
An existing local account is adopted by a federated identity only when the
provider asserts the address is verified, so an attacker who can set their own
email at the provider cannot take over an account. Federated accounts never
receive installation administrator rights.

On the Kubernetes runtime an Agent Pod is denied its own service account token,
so an untrusted Agent never holds a credential for the cluster API. The egress
proxy is only a boundary if the Agent cannot route around it: under Docker that
comes from an internal network, under Kubernetes from a NetworkPolicy the worker
writes. That policy is inert on a CNI that does not enforce NetworkPolicy, in
which case Agent Pods have unrestricted egress regardless of the Manifest
allowlist. Enforcement is verified against Calico, including a check that an
Agent Pod cannot open a direct connection to the internet; see
docs/kubernetes.md.

## Important limitation

Docker containers share the host kernel. This release is suitable for
organization-controlled Agent images, but is not a hardened sandbox for
hostile kernel-exploit workloads. Run untrusted third-party images on a
dedicated VM. A future runtime provider may use gVisor, Kata Containers, or
Firecracker without changing the Agent Protocol.

Provider credentials must use platform Secret references. Direct credential
mode intentionally gives the Agent access to that credential and therefore has
a weaker governance boundary than gateway mode.

Secrets are encrypted at rest with an installation key that must not be stored
in PostgreSQL. Gateway-mode provider credentials are decrypted only inside the
trusted control plane. Explicit runtime secrets cross the trusted worker API,
exist briefly in worker memory and a per-session Docker volume, and are removed
after container cleanup. A worker or Docker daemon compromise exposes active
Session secrets.

Agent container HTTP and HTTPS traffic uses a per-Session authenticated proxy.
The proxy matches the destination host and optional port against the immutable
Agent Manifest's `network.egressAllow` entries and emits durable audit events
for allowed, failed, and denied requests. Empty allowlists deny outbound
HTTP/HTTPS. Exact hosts, exact host-and-port pairs, and `*.example.com`
subdomain wildcards are supported.

An SSE MCP server advertises the endpoint its messages are posted to. That value
is untrusted: it is resolved against the registered base URL and rejected unless
the scheme and host match, so a compromised server cannot turn the Control Plane
into a request-forgery pivot. MCP server credentials are decrypted only inside
the trusted Control Plane and are never visible to the Agent.

The Control Plane never spawns an administrator-supplied process: that would
place arbitrary process execution in the same trust domain as every decrypted
tenant secret. A stdio MCP server is authorized in the Control Plane and
executed by the runtime worker, in an unprivileged read-only container that is
resource capped, joined to the internal runtime network behind the calling
Session's egress proxy, and destroyed after the single call. Its image is
administrator-supplied and shares the runner kernel, so the Docker isolation
caveat above applies to it as well.

Model Provider and remote MCP endpoints are administrator-controlled,
platform-mediated outbound destinations. Their credentials and transports
terminate in the trusted control plane, so the Agent runtime egress list does
not replace Provider/MCP registration and Manifest binding authorization.
Self-hosted operators should additionally apply infrastructure firewall policy
to the trusted control plane for defense in depth.

When a child Session selects a checkpoint, the control plane validates that
the checkpoint belongs to the same organization, workspace, Agent version, and
parent Session. The worker verifies its SHA-256 digest before writing it to the
Session workspace as a read-only file. Checkpoints are untrusted Agent data and
must still be parsed defensively by the Agent.
