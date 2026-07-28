"""Exercise the stdio MCP transport executed by the runtime worker.

The Control Plane authorizes the call and hands it to the Worker that owns the
Session; the Worker runs the server in a throwaway container. The fixture
server refuses tools/call before initialize, so a result proves the handshake
happened, and it reports whether MCP_CREDENTIAL arrived without echoing it.
"""

from __future__ import annotations

import json
import time

import session_flow as api


STDIO_IMAGE = "multiplayer-agent-platform/stdio-mcp-server:local"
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


def expect_rejected(org_id: str, payload: dict, reason: str) -> None:
    try:
        api.request("POST", f"/api/v1/organizations/{org_id}/mcp-servers", payload)
    except RuntimeError as error:
        if "400" not in str(error):
            raise RuntimeError(f"{reason}: unexpected failure {error}") from error
        return
    raise RuntimeError(f"{reason}: registration was accepted")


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

    # A stdio command needs somewhere to run; registration must say so.
    expect_rejected(
        org_id,
        {
            "name": f"MCP stdio no image {suffix}",
            "transport": "stdio",
            "endpoint": "",
            "command": ["python", "/srv/server.py"],
            "environment": {},
        },
        "stdio server without an image",
    )

    secret_id = ensure_secret(org_id, "MCP server key")
    server = api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/mcp-servers",
        {
            "name": f"MCP stdio E2E {suffix}",
            "transport": "stdio",
            "endpoint": "",
            "image": STDIO_IMAGE,
            "command": ["python", "-u", "/srv/server.py"],
            "environment": {"E2E_DECLARED": "declared-value"},
            "secretId": secret_id,
        },
    )
    if server.get("image") != STDIO_IMAGE:
        raise RuntimeError(f"Registered stdio server did not keep its image: {server}")

    manifest = {
        "apiVersion": "agent-platform.io/v1alpha1",
        "kind": "Agent",
        "metadata": {"name": "mcp-stdio-validation", "version": f"e2e-{suffix}"},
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
                    "arguments": {"message": "stdio tool call"},
                }
            },
        },
    )
    session_id = session["id"]

    # The approval gate must hold before any container is started.
    api.poll_session(
        session_id,
        lambda item: item.get("state") == "waiting_approval",
        "stdio MCP approval",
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
        "stdio MCP Session completion",
        timeout=180,
    )

    events = api.events(session_id)
    started = next(
        (event for event in events if event["type"] == "mcp.tool.started"), None
    )
    if started is None or started["payload"].get("transport") != "stdio":
        raise RuntimeError(f"Tool call did not record the stdio transport: {started}")
    if not any(event["type"] == "mcp.tool.completed" for event in events):
        failures = [e for e in events if e["type"] == "mcp.tool.failed"]
        raise RuntimeError(f"stdio tool call did not complete: {failures}")

    message = next(
        event["payload"]["content"]
        for event in events
        if event["type"] == "agent.message.created"
    )
    if MCP_KEY in message:
        raise RuntimeError("The credential value leaked into the Session timeline.")

    # The Agent renders the JSON-RPC envelope into a fenced block. Parse it
    # rather than substring-matching, so the nested escaping cannot make a
    # broken assertion look like a passing one.
    fenced = message.split("```json", 1)[1].split("```", 1)[0]
    tool_text = json.loads(fenced)["result"]["content"][0]["text"]
    echoed = json.loads(tool_text.removeprefix("stdio echo: "))

    if echoed["arguments"] != {"message": "stdio tool call"}:
        raise RuntimeError(f"Tool arguments were not forwarded: {echoed}")
    if not echoed["credentialPresent"]:
        raise RuntimeError("The bound secret never reached the tool container.")
    if echoed["declaredEnv"] != "declared-value":
        raise RuntimeError("The registered environment was not applied.")

    print(
        json.dumps(
            {
                "sessionId": session_id,
                "state": completed["state"],
                "transport": "stdio",
                "imageRequired": "passed",
                "approvalGate": "passed",
                "handshake": "passed",
                "credentialInjection": "passed",
            },
            indent=2,
        )
    )


if __name__ == "__main__":
    main()
