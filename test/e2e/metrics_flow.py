"""Check that both binaries expose a scrapeable, correctly shaped registry.

Unit tests cover the exposition format. What only a live stack can show is that
the endpoint is bound on its own port, that the API port does not serve it, and
that the counters moved because real work happened — the earlier flows in the
suite are what put the numbers there.
"""

from __future__ import annotations

import os
import urllib.error
import urllib.request

import session_flow as api


CONTROL_PLANE_METRICS = os.environ.get(
    "AGENT_PLATFORM_METRICS_URL", "http://localhost:9090"
)
WORKER_METRICS = os.environ.get(
    "AGENT_PLATFORM_WORKER_METRICS_URL", "http://localhost:9091"
)


def scrape(base: str) -> str:
    with urllib.request.urlopen(f"{base}/metrics", timeout=15) as response:
        content_type = response.headers.get("Content-Type", "")
        if "text/plain" not in content_type:
            raise AssertionError(f"{base}: unexpected content type {content_type!r}")
        return response.read().decode()


def require(body: str, source: str, *needles: str) -> None:
    for needle in needles:
        if needle not in body:
            raise AssertionError(f"{source}: expected {needle!r} in the scrape")


def series_names(body: str) -> set[str]:
    names = set()
    for line in body.splitlines():
        if not line or line.startswith("#"):
            continue
        name = line.split("{", 1)[0].split(" ", 1)[0]
        names.add(name)
    return names


def check_control_plane() -> None:
    body = scrape(CONTROL_PLANE_METRICS)
    require(
        body,
        "control plane",
        "# TYPE http_requests_total counter",
        "# TYPE http_request_duration_seconds histogram",
        "http_request_duration_seconds_bucket",
        "go_goroutines ",
    )
    # The suite has driven real traffic by now, so these must have moved.
    if 'http_requests_total{route="/healthz"' not in body:
        raise AssertionError("control plane: no request was ever counted")
    print("control plane exposes", len(series_names(body)), "metric families")


def check_no_tenant_identifiers(body: str) -> None:
    """Nothing tenant-scoped may appear in a label.

    An identifier in a label is both an unbounded series and a disclosure of
    who is using the installation, so the fixture's own identifiers are used as
    canaries here.
    """
    organizations = api.request("GET", "/api/v1/organizations")["items"]
    canaries = [organization["id"] for organization in organizations]
    canaries += [organization["name"] for organization in organizations]
    for canary in canaries:
        if canary and canary in body:
            raise AssertionError(f"a tenant identifier reached a label: {canary}")


def check_api_port_does_not_serve_metrics() -> None:
    try:
        with urllib.request.urlopen(f"{api.BASE_URL}/metrics", timeout=10) as response:
            status = response.status
    except urllib.error.HTTPError as error:
        status = error.code
    if status != 404:
        raise AssertionError(
            f"the API port served /metrics with status {status}; "
            "the registry must not be reachable where tenants are"
        )


def check_worker() -> None:
    body = scrape(WORKER_METRICS)
    require(
        body,
        "worker",
        "# TYPE agent_runtime_claims_total counter",
        "go_goroutines ",
    )
    # Every earlier flow started a Session on this Runner.
    if "agent_session_starts_total" not in body:
        raise AssertionError("worker: no Session start was ever counted")
    print("worker exposes", len(series_names(body)), "metric families")


def main() -> None:
    api.request(
        "POST",
        "/api/v1/auth/login",
        {"email": api.EMAIL, "password": api.PASSWORD},
    )
    check_control_plane()
    check_no_tenant_identifiers(scrape(CONTROL_PLANE_METRICS))
    check_api_port_does_not_serve_metrics()
    check_worker()
    print("metrics flow passed")


if __name__ == "__main__":
    main()
