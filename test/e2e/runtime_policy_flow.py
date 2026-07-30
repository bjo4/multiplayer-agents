"""Exercise enforced network egress and checkpoint resume/fork."""

from __future__ import annotations

import json
import time

import session_flow as api


def register_agent(
    org_id: str,
    workspace_id: str,
    name: str,
    version: str,
    egress_allow: list[str],
) -> dict:
    return api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/workspaces/{workspace_id}/agents",
        {
            "manifest": {
                "apiVersion": "agent-platform.io/v1alpha1",
                "kind": "Agent",
                "metadata": {"name": name, "version": version},
                "runtime": {
                    "image": "multiplayer-agent-platform/research-report-agent:local",
                    "command": [],
                    "user": "10001:10001",
                    "timeoutSeconds": 300,
                    "resources": {"cpus": 0.5, "memoryMB": 256, "pidsLimit": 64},
                },
                "models": [],
                "mcpServers": [],
                "skills": [],
                "secrets": [],
                "network": {"egressAllow": egress_allow},
                "collaboration": {
                    "allowIntervention": True,
                    "allowHandoff": True,
                },
            }
        },
    )


def start_session(org_id: str, workspace_id: str, payload: dict) -> dict:
    return api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/workspaces/{workspace_id}/sessions",
        payload,
    )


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

    checkpoint_agent = register_agent(
        org_id,
        workspace_id,
        "checkpoint-resume-validation",
        f"e2e-{suffix}",
        [],
    )
    parent = start_session(
        org_id,
        workspace_id,
        {
            "agentVersionId": checkpoint_agent["id"],
            # Above the 1 MB a Kubernetes Secret can carry, so the checkpoint
            # has to travel by fetch rather than by mounted Secret.
            "input": {
                "checkpointTest": {
                    "content": "durable restored state",
                    "sizeBytes": 1_500_000,
                }
            },
        },
    )
    api.poll_session(
        parent["id"],
        lambda item: item.get("state") == "succeeded",
        "checkpoint creation",
        timeout=120,
    )
    checkpoints = api.request(
        "GET", f"/api/v1/sessions/{parent['id']}/checkpoints"
    )["items"]
    if len(checkpoints) != 1:
        raise RuntimeError(f"Expected one checkpoint, received {checkpoints}")
    checkpoint = checkpoints[0]
    child = start_session(
        org_id,
        workspace_id,
        {
            "agentVersionId": checkpoint_agent["id"],
            "input": {"checkpointTest": {"content": "unused"}},
            "parentSessionId": parent["id"],
            "checkpointId": checkpoint["id"],
        },
    )
    api.poll_session(
        child["id"],
        lambda item: item.get("state") == "succeeded",
        "checkpoint restore",
        timeout=120,
    )
    child_events = api.events(child["id"])
    restored = next(
        (
            event["payload"].get("content", "")
            for event in child_events
            if event["type"] == "agent.message.created"
        ),
        "",
    )
    if "durable restored state" not in restored:
        raise RuntimeError("Restored checkpoint content did not reach the child Agent.")
    if "1500000 bytes" not in restored:
        raise RuntimeError(f"The checkpoint was truncated in transit: {restored}")

    target = "http://agent-platform-model-mock:8000/egress"
    allowed_agent = register_agent(
        org_id,
        workspace_id,
        "egress-allow-validation",
        f"e2e-{suffix}",
        ["agent-platform-model-mock:8000"],
    )
    allowed = start_session(
        org_id,
        workspace_id,
        {
            "agentVersionId": allowed_agent["id"],
            "input": {"egressTest": {"url": target}},
        },
    )
    api.poll_session(
        allowed["id"],
        lambda item: item.get("state") == "succeeded",
        "allowed egress",
        timeout=120,
    )
    allowed_events = api.events(allowed["id"])
    if not any(event["type"] == "network.egress.completed" for event in allowed_events):
        raise RuntimeError("Allowed egress was not forwarded through the policy proxy.")

    denied_agent = register_agent(
        org_id,
        workspace_id,
        "egress-deny-validation",
        f"e2e-{suffix}",
        [],
    )
    denied = start_session(
        org_id,
        workspace_id,
        {
            "agentVersionId": denied_agent["id"],
            "input": {"egressTest": {"url": target}},
        },
    )
    api.poll_session(
        denied["id"],
        lambda item: item.get("state") == "succeeded",
        "denied egress",
        timeout=120,
    )
    denied_events = api.events(denied["id"])
    if not any(event["type"] == "network.egress.denied" for event in denied_events):
        raise RuntimeError("Denied egress did not emit its policy event.")

    print(
        json.dumps(
            {
                "parentSessionId": parent["id"],
                "childSessionId": child["id"],
                "checkpointRestore": "passed",
                "checkpointAboveSecretLimit": "passed",
                "allowedEgress": "passed",
                "deniedEgress": "passed",
            },
            indent=2,
        )
    )


if __name__ == "__main__":
    main()
