"""Seed the fixture data and run every end-to-end flow against a live stack.

Usage:
    python test/e2e/run_all.py [flow ...]

With no arguments it seeds and runs the full suite in dependency order.
`management_flow` reuses an Agent registered by `session_flow`, and the two
disruptive flows that restart services or detach container networks run last.
"""

from __future__ import annotations

import os
import subprocess
import sys
import time
from pathlib import Path


HERE = Path(__file__).resolve().parent

# Ordered: fixtures first, then read-mostly flows, then the flows that restart
# services or manipulate Docker networks.
FLOWS = [
    "seed",
    "session_flow",
    "mcp_flow",
    "mcp_sse_flow",
    "mcp_stdio_flow",
    "oidc_flow",
    "management_flow",
    "runtime_policy_flow",
    # After the flows above, so the counters it reads have something in them.
    "metrics_flow",
    "trace_flow",
    "durable_command_flow",
    "recovery_flow",
]


def run(flow: str) -> tuple[bool, float]:
    print(f"\n=== {flow} ===", flush=True)
    started = time.monotonic()
    result = subprocess.run(
        [sys.executable, f"{flow}.py"],
        cwd=HERE,
        env={**os.environ, "PYTHONPATH": str(HERE)},
    )
    return result.returncode == 0, time.monotonic() - started


def main() -> int:
    selected = sys.argv[1:] or FLOWS
    unknown = [flow for flow in selected if not (HERE / f"{flow}.py").exists()]
    if unknown:
        print(f"Unknown flow(s): {', '.join(unknown)}", file=sys.stderr)
        return 2

    results: list[tuple[str, bool, float]] = []
    for flow in selected:
        passed, elapsed = run(flow)
        results.append((flow, passed, elapsed))
        if not passed:
            # Later flows assume the fixtures and Sessions created by earlier
            # ones, so a failure makes the remaining results meaningless.
            break

    print("\n=== summary ===")
    for flow, passed, elapsed in results:
        print(f"{'PASS' if passed else 'FAIL'}  {flow}  ({elapsed:.1f}s)")
    skipped = [flow for flow in selected if flow not in {name for name, _, _ in results}]
    for flow in skipped:
        print(f"SKIP  {flow}")

    return 0 if all(passed for _, passed, _ in results) else 1


if __name__ == "__main__":
    raise SystemExit(main())
