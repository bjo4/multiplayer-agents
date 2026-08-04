"""Verify that one trace spans several processes.

The unit tests own the wire format and the propagation rules. What only a live
stack can show is the thing the feature exists for: a Session created by an HTTP
request, handed to a Worker through a PostgreSQL queue that carries no header,
and run as a container, comes back as a single trace rather than three unrelated
ones.
"""

from __future__ import annotations

import json
import os
import time
import urllib.request

import session_flow as api


COLLECTOR = os.environ.get("AGENT_PLATFORM_TRACE_COLLECTOR", "http://localhost:4318")


def spans() -> list[dict]:
    with urllib.request.urlopen(f"{COLLECTOR}/spans", timeout=15) as response:
        return json.loads(response.read())["items"]


def forget() -> None:
    request = urllib.request.Request(f"{COLLECTOR}/spans", method="DELETE")
    with urllib.request.urlopen(request, timeout=15):
        pass


def poll_spans(predicate, description: str, timeout: float = 90) -> list[dict]:
    """Wait for the exporter to catch up.

    Spans are batched and flushed on a timer, so they arrive after the work
    they describe. This is the one place the suite has to wait for something
    that is deliberately not synchronous.
    """
    deadline = time.monotonic() + timeout
    latest: list[dict] = []
    while time.monotonic() < deadline:
        latest = spans()
        if predicate(latest):
            return latest
        time.sleep(2)
    raise AssertionError(
        f"{description}; collected {len(latest)} spans: "
        f"{sorted({(span['service'], span['name']) for span in latest})}"
    )


def run_session() -> str:
    api.request(
        "POST", "/api/v1/auth/login", {"email": api.EMAIL, "password": api.PASSWORD}
    )
    organizations = api.request("GET", "/api/v1/organizations")["items"]
    organization = next(
        (item for item in organizations if item["name"] == "Integration Test"),
        organizations[0],
    )
    org_id = organization["id"]
    workspaces = api.request("GET", f"/api/v1/organizations/{org_id}/workspaces")["items"]
    workspace = next(
        (item for item in workspaces if item["name"] == "Runtime Lab"), workspaces[0]
    )
    agents = api.request(
        "GET", f"/api/v1/organizations/{org_id}/workspaces/{workspace['id']}/agents"
    )["items"]
    if not agents:
        raise AssertionError("no Agent is registered; run session_flow first")

    session = api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/workspaces/{workspace['id']}/sessions",
        {"agentVersionId": agents[0]["id"], "input": {"topic": "tracing"}},
    )
    api.poll_session(
        session["id"],
        lambda latest: latest.get("state") in {"running", "succeeded"},
        "the Session to start",
        timeout=120,
    )
    return session["id"]


def check_one_trace_crosses_processes(session_id: str) -> dict:
    """The Worker's span must share a trace with the request that queued it."""

    def started(collected: list[dict]) -> bool:
        return any(
            span["name"] == "session.start"
            and span["attributes"].get("agent_platform.session.id") == session_id
            for span in collected
        )

    collected = poll_spans(started, "no session.start span was ever exported")

    start = next(
        span
        for span in collected
        if span["name"] == "session.start"
        and span["attributes"].get("agent_platform.session.id") == session_id
    )
    if start["service"] != "agent-platform-runtime-worker":
        raise AssertionError(f"session.start came from {start['service']!r}")
    if not start["parentSpanId"]:
        raise AssertionError(
            "session.start has no parent; the trace context did not survive the "
            "PostgreSQL job queue"
        )

    in_trace = [span for span in collected if span["traceId"] == start["traceId"]]
    services = {span["service"] for span in in_trace}
    if len(services) < 2:
        raise AssertionError(
            f"the trace stayed inside one process: {services}"
        )
    creator = [
        span
        for span in in_trace
        if span["service"] == "agent-platform-control-plane"
        and span["attributes"].get("http.route", "").endswith("/sessions")
    ]
    if not creator:
        raise AssertionError(
            "the Worker's trace does not contain the request that created the "
            f"Session; it holds {sorted({span['name'] for span in in_trace})}"
        )
    return {
        "traceId": start["traceId"],
        "services": sorted(services),
        "spans": len(in_trace),
    }


def check_the_agent_joined_the_trace(trace_id: str) -> str:
    """The Agent's own calls must land in its Session's trace.

    This is the only assertion that exercises the whole container hop: the
    runtime provider putting TRACEPARENT into the Agent's environment, the
    Python SDK sending it, and the Control Plane extracting it again. A span
    here proves all three, which no unit test can.
    """

    def agent_called(collected: list[dict]) -> bool:
        return any(
            span["traceId"] == trace_id
            and span["attributes"].get("http.route", "").startswith("/agent/v1/")
            for span in collected
        )

    collected = poll_spans(
        agent_called,
        "no Agent request joined the Session's trace; the container hop is broken",
    )
    routes = sorted(
        {
            span["attributes"]["http.route"]
            for span in collected
            if span["traceId"] == trace_id
            and span["attributes"].get("http.route", "").startswith("/agent/v1/")
        }
    )
    return routes[0]


def check_route_labels_are_templates(collected: list[dict]) -> None:
    """A span name must not carry an identifier.

    A trace backend indexes operation names the way a metrics backend indexes
    labels, so a name built from the path would make every Session its own
    operation.
    """
    for span in collected:
        route = span["attributes"].get("http.route")
        if route and any(part.count("-") >= 4 for part in route.split("/")):
            raise AssertionError(f"a span route carries an identifier: {route}")


def main() -> None:
    forget()
    session_id = run_session()
    summary = check_one_trace_crosses_processes(session_id)
    agent_route = check_the_agent_joined_the_trace(summary["traceId"])
    check_route_labels_are_templates(spans())
    print(json.dumps({"sessionId": session_id, **summary, "agentRoute": agent_route}, indent=2))
    print("trace flow passed")


if __name__ == "__main__":
    main()
