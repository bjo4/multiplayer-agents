"""Exercise streamable HTTP MCP allowlist and approval execution."""

from __future__ import annotations

import json
import time

import session_flow as api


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
    workspace = api.request(
        "GET", f"/api/v1/organizations/{org_id}/workspaces"
    )["items"][0]
    workspace_id = workspace["id"]
    suffix = int(time.time())
    server = api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/mcp-servers",
        {
            "name": f"MCP E2E {suffix}",
            "transport": "streamable-http",
            "endpoint": "http://agent-platform-model-mock:8000/mcp",
            "command": [],
            "environment": {},
        },
    )
    manifest = {
        "apiVersion": "agent-platform.io/v1alpha1",
        "kind": "Agent",
        "metadata": {"name": "mcp-validation", "version": f"e2e-{suffix}"},
        "runtime": {
            "image": "multiplayer-agent-platform/research-report-agent:local",
            "command": [],
            "user": "10001:10001",
            "timeoutSeconds": 600,
            "resources": {"cpus": 0.5, "memoryMB": 256, "pidsLimit": 64},
        },
        "models": [],
        "mcpServers": [
            {
                "serverRef": server["id"],
                "tools": {"allow": ["echo"], "requireApproval": ["echo"]},
            }
        ],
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
                    "arguments": {"message": "approved tool call"},
                }
            },
        },
    )
    session_id = session["id"]
    api.poll_session(
        session_id,
        lambda item: item.get("state") == "waiting_approval",
        "MCP approval",
        timeout=120,
    )
    approval_event = next(
        event
        for event in api.events(session_id)
        if event["type"] == "approval.requested"
        and event["payload"].get("toolName", "").startswith("mcp:")
    )
    api.request(
        "POST",
        f"/api/v1/approvals/{approval_event['payload']['approvalId']}/resolve",
        {"decision": "approved"},
    )
    completed = api.poll_session(
        session_id,
        lambda item: item.get("state") == "succeeded",
        "MCP Session completion",
        timeout=120,
    )
    events = api.events(session_id)
    if not any(event["type"] == "mcp.tool.completed" for event in events):
        raise RuntimeError("MCP tool completion event was not emitted.")
    message = next(
        event["payload"]["content"]
        for event in events
        if event["type"] == "agent.message.created"
    )
    if "approved tool call" not in message:
        raise RuntimeError("MCP result did not reach the Agent.")
    print(
        json.dumps(
            {
                "sessionId": session_id,
                "state": completed["state"],
                "transport": "streamable-http",
                "approvalGate": "passed",
                "toolResult": "passed",
            },
            indent=2,
        )
    )


if __name__ == "__main__":
    main()
