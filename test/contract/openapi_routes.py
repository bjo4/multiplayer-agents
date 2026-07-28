"""Fail when api/openapi.yaml and the implemented routes drift apart.

The contract silently fell 17 paths behind the router once; this keeps that
from happening again. Path parameter names are normalized away because the
spec uses camelCase (`{sessionId}`) while the Go router uses `{sessionID}`.
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

import yaml


ROOT = Path(__file__).resolve().parents[2]
SPEC = ROOT / "api" / "openapi.yaml"
ROUTER = ROOT / "internal" / "httpapi" / "server.go"

# Operational probes are intentionally outside the published contract; they are
# not proxied to the browser origin.
EXCLUDED = {"/healthz", "/readyz"}


def normalize(path: str) -> str:
    return re.sub(r"\{[^}]+\}", "{}", path)


def documented() -> set[str]:
    spec = yaml.safe_load(SPEC.read_text())
    return {normalize(path) for path in spec["paths"]}


def implemented() -> set[str]:
    source = ROUTER.read_text()
    routes = set()
    for _method, path in re.findall(r'mux\.(?:HandleFunc|Handle)\("(\w+) ([^"]+)"', source):
        if path not in EXCLUDED:
            routes.add(normalize(path))
    return routes


def main() -> int:
    spec_paths, router_paths = documented(), implemented()
    if not router_paths:
        print(f"No routes parsed from {ROUTER}; the check is broken.", file=sys.stderr)
        return 2

    missing = sorted(router_paths - spec_paths)
    stale = sorted(spec_paths - router_paths)
    for path in missing:
        print(f"undocumented route: {path}", file=sys.stderr)
    for path in stale:
        print(f"documented but not implemented: {path}", file=sys.stderr)
    if missing or stale:
        return 1

    print(f"OpenAPI contract matches all {len(router_paths)} implemented routes.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
