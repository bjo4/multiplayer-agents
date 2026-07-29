"""Prove two Control Plane instances cooperate on one Session.

Run with the ha profile, which starts a second Control Plane on its own port
sharing the same PostgreSQL, NATS, and object store, and points the runtime
worker at that second instance while Agents keep talking to the first.

That split is the point. A stdio MCP tool call is submitted by the instance the
Agent talks to and claimed by the instance the worker polls, so it can only
complete if the queue is genuinely shared. It used to live in memory, which
bound a call to whichever instance accepted it.
"""

from __future__ import annotations

import http.cookiejar
import json
import os
import time
import urllib.error
import urllib.request

import session_flow as api


SECOND_URL = os.environ.get("AGENT_PLATFORM_URL_2", "http://localhost:8082")
STDIO_IMAGE = "multiplayer-agent-platform/stdio-mcp-server:local"


def second_client():
    """An independent session against the other instance."""
    jar = http.cookiejar.CookieJar()
    client = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar))

    def request(method: str, path: str, payload: dict | None = None) -> dict:
        data = None if payload is None else json.dumps(payload).encode()
        req = urllib.request.Request(
            SECOND_URL + path, data=data, method=method,
            headers={"Accept": "application/json", "Content-Type": "application/json"},
        )
        try:
            with client.open(req, timeout=15) as response:
                body = response.read()
        except urllib.error.HTTPError as error:
            detail = error.read().decode(errors="replace")
            raise RuntimeError(f"{method} {path} returned {error.code}: {detail}") from error
        return json.loads(body) if body else {}

    request("POST", "/api/v1/auth/login", {"email": api.EMAIL, "password": api.PASSWORD})
    return request


def main() -> None:
    api.request("POST", "/api/v1/auth/login", {"email": api.EMAIL, "password": api.PASSWORD})
    other = second_client()

    organizations = api.request("GET", "/api/v1/organizations")["items"]
    organization = next(
        (item for item in organizations if item["name"] == "Integration Test"),
        organizations[0],
    )
    org_id = organization["id"]
    workspace_id = api.request(
        "GET", f"/api/v1/organizations/{org_id}/workspaces"
    )["items"][0]["id"]
    suffix = int(time.time())

    # 1. The same browser session is not shared, but the same account and data
    #    are: the second instance sees what the first created.
    if not any(item["id"] == org_id for item in other("GET", "/api/v1/organizations")["items"]):
        raise RuntimeError("the second instance cannot see the organization")

    # 2. Register a stdio MCP server on instance 2, then use it from instance 1.
    server = other(
        "POST",
        f"/api/v1/organizations/{org_id}/mcp-servers",
        {
            "name": f"MCP HA {suffix}",
            "transport": "stdio",
            "endpoint": "",
            "image": STDIO_IMAGE,
            "command": ["python", "-u", "/srv/server.py"],
            "environment": {},
        },
    )
    manifest = {
        "apiVersion": "agent-platform.io/v1alpha1",
        "kind": "Agent",
        "metadata": {"name": "ha-validation", "version": f"e2e-{suffix}"},
        "runtime": {
            "image": "multiplayer-agent-platform/research-report-agent:local",
            "command": [],
            "user": "10001:10001",
            "timeoutSeconds": 600,
            "resources": {"cpus": 0.5, "memoryMB": 256, "pidsLimit": 64},
        },
        "models": [],
        "mcpServers": [{"serverRef": server["id"], "tools": {"allow": ["echo"]}}],
        "skills": [],
        "secrets": [],
        "network": {"egressAllow": []},
        "collaboration": {"allowIntervention": True, "allowHandoff": True},
    }
    agent = api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/workspaces/{workspace_id}/agents",
        {"manifest": manifest},
    )

    # 3. Start the Session on instance 1. The worker polls instance 2, so the
    #    runtime job is claimed there.
    session = api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/workspaces/{workspace_id}/sessions",
        {
            "agentVersionId": agent["id"],
            "input": {
                "mcp": {
                    "serverRef": server["id"],
                    "toolName": "echo",
                    "arguments": {"message": "ha tool call"},
                }
            },
        },
    )
    session_id = session["id"]

    # The Agent posts its stdio tool call to instance 1; only instance 2 hands
    # work to the worker. Completing at all is the cross-instance proof.
    completed = api.poll_session(
        session_id,
        lambda item: item.get("state") == "succeeded",
        "cross-instance stdio MCP completion",
        timeout=180,
    )

    events = api.events(session_id)
    if not any(event["type"] == "mcp.tool.completed" for event in events):
        failures = [e for e in events if e["type"] == "mcp.tool.failed"]
        raise RuntimeError(f"the cross-instance tool call did not complete: {failures}")

    # 4. Both instances agree on the finished Session and its event log.
    from_second = other("GET", f"/api/v1/sessions/{session_id}")
    if from_second["state"] != completed["state"] or from_second["version"] != completed["version"]:
        raise RuntimeError(
            f"instances disagree: {completed['state']}/{completed['version']} "
            f"vs {from_second['state']}/{from_second['version']}"
        )
    second_events = other("GET", f"/api/v1/sessions/{session_id}/events")["items"]
    if len(second_events) != len(events):
        raise RuntimeError(
            f"event replay differs: {len(events)} vs {len(second_events)}"
        )

    print(
        json.dumps(
            {
                "sessionId": session_id,
                "state": completed["state"],
                "sharedData": "passed",
                "crossInstanceStdioMCP": "passed",
                "consistentReplay": "passed",
                "events": len(events),
            },
            indent=2,
        )
    )


if __name__ == "__main__":
    main()
