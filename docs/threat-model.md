# Threat model

## Trust boundaries

The control plane and runtime worker are trusted. Agent images, session input,
MCP responses, and generated files are untrusted. Only the runtime worker may
access the Docker daemon.

Agent containers use a read-only root filesystem, non-root identity, dropped
Linux capabilities, `no-new-privileges`, resource limits, a dedicated volume,
and an internal Docker network. They do not receive the Docker socket.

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

Model Provider and remote MCP endpoints are administrator-controlled outbound
destinations. Production deployments must combine application authorization
with network egress allowlists or a filtering proxy; URL validation alone is
not an SSRF boundary.
