"""Verify Agent reconnect and Worker lease recovery against a live Docker stack."""

from __future__ import annotations

import json
import os
import subprocess
import time
import urllib.error
from pathlib import Path

import session_flow as api


DOCKER_EXE = os.environ.get("DOCKER_BIN", "docker")
COMPOSE_FILE = os.environ.get(
    "AGENT_PLATFORM_COMPOSE_FILE",
    str(Path(__file__).resolve().parents[2] / "compose.yaml"),
)


def restart(service: str) -> None:
    subprocess.run(
        [DOCKER_EXE, "compose", "-f", COMPOSE_FILE, "restart", service],
        check=True,
        timeout=90,
    )


def wait_for_api(timeout: int = 60) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            api.request("GET", "/api/v1/organizations")
            return
        except (OSError, RuntimeError, urllib.error.URLError):
            time.sleep(0.5)
    raise TimeoutError("Control Plane did not become available after restart.")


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
    workspaces = api.request(
        "GET", f"/api/v1/organizations/{org_id}/workspaces"
    )["items"]
    workspace = next(
        (item for item in workspaces if item["name"] == "Runtime Lab"),
        workspaces[0],
    )
    workspace_id = workspace["id"]
    providers = api.request(
        "GET", f"/api/v1/organizations/{org_id}/model-providers"
    )["items"]
    provider = next(
        item
        for item in providers
        if "agent-platform-model-mock" in item.get("baseUrl", "")
    )

    manifest = {
        "apiVersion": "agent-platform.io/v1alpha1",
        "kind": "Agent",
        "metadata": {
            "name": "runtime-recovery-validation",
            "version": f"e2e-{int(time.time())}",
        },
        "runtime": {
            "image": "multiplayer-agent-platform/research-report-agent:local",
            "command": [],
            "user": "10001:10001",
            "timeoutSeconds": 900,
            "resources": {"cpus": 0.5, "memoryMB": 256, "pidsLimit": 64},
        },
        "models": [
            {
                "name": "primary",
                "providerRef": provider["id"],
                "model": "model-reasoning",
                "mode": "gateway",
            }
        ],
        "mcpServers": [],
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
            "input": {"topic": "runtime recovery"},
        },
    )
    session_id = session["id"]
    waiting = api.poll_session(
        session_id,
        lambda item: item.get("state") == "waiting_approval",
        "waiting_approval",
    )
    original_worker = waiting["workerId"]
    approval_event = next(
        event
        for event in api.events(session_id)
        if event["type"] == "approval.requested"
    )
    approval_id = approval_event["payload"]["approvalId"]

    restart("control-plane")
    wait_for_api()
    time.sleep(3)
    current = api.request("GET", f"/api/v1/sessions/{session_id}")
    api.request(
        "POST",
        f"/api/v1/sessions/{session_id}/commands",
        {
            "type": "instruction",
            "expectedVersion": current["version"],
            "payload": {"content": "Confirm the reconnect path."},
        },
    )
    api.poll_events(
        session_id,
        lambda items: any(
            event["type"] == "agent.message.created"
            and "Confirm the reconnect path." in event["payload"].get("content", "")
            for event in items
        ),
        "Agent response after Control Plane restart",
        timeout=45,
    )

    restart("runtime-worker")
    recovered = api.poll_session(
        session_id,
        lambda item: (
            item.get("workerId")
            and item["workerId"] != original_worker
            and item.get("state") == "waiting_approval"
        ),
        "new Worker ownership after lease expiry",
        timeout=60,
    )
    api.poll_events(
        session_id,
        lambda items: any(
            event["type"] == "session.runtime.recovered" for event in items
        ),
        "runtime recovery event",
    )

    api.request(
        "POST",
        f"/api/v1/approvals/{approval_id}/resolve",
        {"decision": "approved"},
    )
    completed = api.poll_session(
        session_id,
        lambda item: item.get("state") == "succeeded",
        "succeeded after Worker recovery",
    )
    print(
        json.dumps(
            {
                "sessionId": session_id,
                "state": completed["state"],
                "originalWorkerId": original_worker,
                "recoveredWorkerId": recovered["workerId"],
                "agentReconnect": "passed",
                "workerLeaseRecovery": "passed",
            },
            indent=2,
        )
    )


if __name__ == "__main__":
    main()
