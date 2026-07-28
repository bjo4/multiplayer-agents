"""Verify a command is replayed after the Agent transport reconnects."""

from __future__ import annotations

import json
import os
import subprocess
import time

import session_flow as api


DOCKER_EXE = os.environ.get("DOCKER_BIN", "docker")
RUNTIME_NETWORK = os.environ.get("RUNTIME_NETWORK", "agent-platform-runtime")


def docker(*arguments: str) -> None:
    subprocess.run([DOCKER_EXE, *arguments], check=True, timeout=60)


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
            "name": "durable-command-validation",
            "version": f"e2e-{int(time.time())}",
        },
        "runtime": {
            "image": "multiplayer-agent-platform/research-report-agent:local",
            "command": [],
            "user": "10001:10001",
            "timeoutSeconds": 600,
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
            "input": {"topic": "durable command delivery"},
        },
    )
    session_id = session["id"]
    waiting = api.poll_session(
        session_id,
        lambda item: item.get("state") == "waiting_approval",
        "waiting_approval",
    )
    approval_event = next(
        event
        for event in api.events(session_id)
        if event["type"] == "approval.requested"
    )
    approval_id = approval_event["payload"]["approvalId"]
    container = f"agent-platform-session-{session_id}"

    disconnected = False
    try:
        docker("network", "disconnect", RUNTIME_NETWORK, container)
        disconnected = True
        time.sleep(2)
        api.request(
            "POST",
            f"/api/v1/sessions/{session_id}/commands",
            {
                "type": "instruction",
                "expectedVersion": waiting["version"],
                "payload": {"content": "Replay this durable instruction."},
            },
        )
        time.sleep(1)
        docker("network", "connect", RUNTIME_NETWORK, container)
        disconnected = False
        replayed = api.poll_events(
            session_id,
            lambda items: any(
                event["type"] == "agent.message.created"
                and "Replay this durable instruction."
                in event["payload"].get("content", "")
                for event in items
            ),
            "Agent response to replayed command",
            timeout=60,
        )
    finally:
        if disconnected:
            subprocess.run(
                [DOCKER_EXE, "network", "connect", RUNTIME_NETWORK, container],
                check=False,
                timeout=60,
            )

    api.request(
        "POST",
        f"/api/v1/approvals/{approval_id}/resolve",
        {"decision": "approved"},
    )
    completed = api.poll_session(
        session_id,
        lambda item: item.get("state") == "succeeded",
        "succeeded",
    )
    print(
        json.dumps(
            {
                "sessionId": session_id,
                "state": completed["state"],
                "durableReplay": "passed",
                "instructionEvents": sum(
                    event["type"] == "human.instruction.created"
                    for event in replayed
                ),
            },
            indent=2,
        )
    )


if __name__ == "__main__":
    main()
