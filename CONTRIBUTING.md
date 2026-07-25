# Contributing

Contributions are welcome under the Apache-2.0 license.

1. Open an issue or short design discussion for protocol, schema, security, or
   persistence changes.
2. Add tests for observable behavior and failure handling.
3. Run `go test ./...`, the Web build, and the Compose validation before
   submitting a change.
4. Sign commits with the Developer Certificate of Origin:
   `Signed-off-by: Your Name <you@example.com>`.

Public Agent Protocol and Manifest changes must remain backward compatible
within a released API version. Security vulnerabilities must follow
[SECURITY.md](SECURITY.md), not a public issue.

