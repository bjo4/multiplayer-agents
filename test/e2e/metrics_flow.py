"""Check that both binaries expose a scrapeable, correctly shaped registry.

Unit tests cover the exposition format. What only a live stack can show is that
the endpoint is bound on its own port, that the API port does not serve it, and
that the counters moved because real work happened — the earlier flows in the
suite are what put the numbers there.
"""

from __future__ import annotations

import os
import time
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


def poll_scrape(base: str, needle: str, timeout: float = 10.0) -> str:
    """Scrape until `needle` appears.

    A request is counted in a deferred block that runs after the handler
    returns, which can be marginally after the client has its response. The
    window is tiny, but "send a request, then scrape" would race it.
    """
    deadline = time.monotonic() + timeout
    body = ""
    while time.monotonic() < deadline:
        body = scrape(base)
        if needle in body:
            return body
        time.sleep(0.3)
    raise AssertionError(f"{base}: {needle!r} never appeared in the scrape")


def check_control_plane() -> None:
    # Asserted against traffic this flow just caused, rather than against
    # whatever earlier flows happen to have touched: the login above is the one
    # request guaranteed to have reached this instance.
    body = poll_scrape(
        CONTROL_PLANE_METRICS, 'http_requests_total{route="/api/v1/auth/login"'
    )
    require(
        body,
        "control plane",
        "# TYPE http_requests_total counter",
        "# TYPE http_request_duration_seconds histogram",
        "http_request_duration_seconds_bucket",
        "go_goroutines ",
    )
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


def check_public_origin_does_not_serve_metrics() -> None:
    """The address browsers reach must never hand out the registry.

    Under Compose that address is the web proxy: it serves the console and
    forwards /api and /agent to the Control Plane, so /metrics falls through to
    the single-page app rather than 404ing. The status is therefore not the
    thing to assert on — what matters is that nothing there answers with an
    exposition. That the API mux itself has no /metrics route is covered by
    TestMetricsAreNotMountedOnTheAPI, which can address the mux directly.
    """
    try:
        with urllib.request.urlopen(f"{api.BASE_URL}/metrics", timeout=10) as response:
            body = response.read().decode(errors="replace")
    except urllib.error.HTTPError as error:
        body = error.read().decode(errors="replace")
    if "# TYPE " in body or "http_requests_total" in body:
        raise AssertionError(
            "the public origin served the metrics registry; it must only be "
            "reachable on the metrics listener"
        )


def check_worker() -> None:
    # The Worker polls the job queue on a timer, so this appears whether or not
    # anything has run on it. Session counters are only reported, not asserted:
    # they depend on earlier flows, and this flow should say something useful
    # when it is run on its own.
    body = poll_scrape(WORKER_METRICS, "agent_runtime_claims_total{")
    require(body, "worker", "go_goroutines ")
    starts = [
        line
        for line in body.splitlines()
        if line.startswith("agent_session_starts_total{")
    ]
    print("worker exposes", len(series_names(body)), "metric families")
    print("worker session starts:", starts or "none yet")


def main() -> None:
    api.request(
        "POST",
        "/api/v1/auth/login",
        {"email": api.EMAIL, "password": api.PASSWORD},
    )
    check_control_plane()
    check_no_tenant_identifiers(scrape(CONTROL_PLANE_METRICS))
    check_public_origin_does_not_serve_metrics()
    check_worker()
    print("metrics flow passed")


if __name__ == "__main__":
    main()
