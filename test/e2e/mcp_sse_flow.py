"""Exercise the HTTP+SSE MCP transport with an injected Secret Store credential.

The mock server's /mcp/messages route rejects unauthenticated posts, so a
completed tool call proves the Control Plane decrypted the registered Secret
and attached it. The Agent container never receives the value.
"""

from __future__ import annotations

import json
import time

import session_flow as api


MCP_KEY = "test-mcp-key-not-production"


def ensure_secret(org_id: str, name: str) -> str:
    items = api.request("GET", f"/api/v1/organizations/{org_id}/secrets").get("items") or []
    for item in items:
        if item["name"] == name:
            return item["id"]
    return api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/secrets",
        {"name": name, "description": "E2E MCP credential.", "value": MCP_KEY},
    )["id"]


def main() -> None:
    api.request(
        "POST",
        "/api/v1/auth/login",
        {"email": api.EMAIL, "password": api.PASSWORD},
    )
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

    secret_id = ensure_secret(org_id, "MCP server key")
    server = api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/mcp-servers",
        {
            "name": f"MCP SSE E2E {suffix}",
            "transport": "sse",
            "endpoint": "http://agent-platform-model-mock:8000/mcp/sse",
            "command": [],
            "environment": {},
            "secretId": secret_id,
        },
    )
    if server.get("secretId") != secret_id:
        raise RuntimeError(f"Registered MCP server did not keep its secret: {server}")

    manifest = {
        "apiVersion": "agent-platform.io/v1alpha1",
        "kind": "Agent",
        "metadata": {"name": "mcp-sse-validation", "version": f"e2e-{suffix}"},
        "runtime": {
            "image": "multiplayer-agent-platform/research-report-agent:local",
            "command": [],
            "user": "10001:10001",
            "timeoutSeconds": 600,
            "resources": {"cpus": 0.5, "memoryMB": 256, "pidsLimit": 64},
        },
        "models": [],
        # No approval gate here; mcp_flow already covers that path.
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
    session = api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/workspaces/{workspace_id}/sessions",
        {
            "agentVersionId": agent["id"],
            "input": {
                "mcp": {
                    "serverRef": server["id"],
                    "toolName": "echo",
                    "arguments": {"message": "sse tool call"},
                }
            },
        },
    )
    session_id = session["id"]
    completed = api.poll_session(
        session_id,
        lambda item: item.get("state") == "succeeded",
        "SSE MCP Session completion",
        timeout=120,
    )

    events = api.events(session_id)
    started = next(
        (event for event in events if event["type"] == "mcp.tool.started"), None
    )
    if started is None or started["payload"].get("transport") != "sse":
        raise RuntimeError(f"Tool call did not record the sse transport: {started}")
    if not any(event["type"] == "mcp.tool.completed" for event in events):
        failures = [e for e in events if e["type"] == "mcp.tool.failed"]
        raise RuntimeError(f"SSE tool call did not complete: {failures}")
    message = next(
        event["payload"]["content"]
        for event in events
        if event["type"] == "agent.message.created"
    )
    if "sse tool call" not in message:
        raise RuntimeError("SSE MCP result did not reach the Agent.")

    print(
        json.dumps(
            {
                "sessionId": session_id,
                "state": completed["state"],
                "transport": "sse",
                "credentialInjection": "passed",
                "toolResult": "passed",
            },
            indent=2,
        )
    )


if __name__ == "__main__":
    main()
