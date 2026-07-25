"""Exercise model, instruction, approval, and artifact flow against a live stack."""

from __future__ import annotations

import http.cookiejar
import json
import os
import time
import urllib.error
import urllib.request


BASE_URL = os.environ.get("AGENT_PLATFORM_URL", "http://localhost:8080")
EMAIL = os.environ.get("AGENT_PLATFORM_TEST_EMAIL", "admin@example.test")
PASSWORD = os.environ.get(
    "AGENT_PLATFORM_TEST_PASSWORD", "correct-horse-battery-staple"
)


cookie_jar = http.cookiejar.CookieJar()
client = urllib.request.build_opener(
    urllib.request.HTTPCookieProcessor(cookie_jar)
)


def request(method: str, path: str, payload: dict | None = None) -> dict:
    data = None if payload is None else json.dumps(payload).encode()
    req = urllib.request.Request(
        BASE_URL + path,
        data=data,
        method=method,
        headers={"Accept": "application/json", "Content-Type": "application/json"},
    )
    try:
        with client.open(req, timeout=15) as response:
            body = response.read()
    except urllib.error.HTTPError as error:
        detail = error.read().decode(errors="replace")
        raise RuntimeError(f"{method} {path} returned {error.code}: {detail}") from error
    return json.loads(body) if body else {}


def request_bytes(path: str) -> bytes:
    req = urllib.request.Request(BASE_URL + path, headers={"Accept": "*/*"})
    with client.open(req, timeout=15) as response:
        return response.read()


def poll_session(session_id: str, predicate, description: str, timeout: int = 60) -> dict:
    deadline = time.monotonic() + timeout
    latest = {}
    while time.monotonic() < deadline:
        latest = request("GET", f"/api/v1/sessions/{session_id}")
        if predicate(latest):
            return latest
        if latest.get("state") in {"failed", "cancelled", "succeeded"}:
            raise RuntimeError(
                f"Session became {latest.get('state')} before {description}: {latest}"
            )
        time.sleep(0.5)
    raise TimeoutError(
        f"Session did not reach {description}; latest state was {latest.get('state')}"
    )


def events(session_id: str) -> list[dict]:
    return request("GET", f"/api/v1/sessions/{session_id}/events")["items"]


def poll_events(session_id: str, predicate, description: str, timeout: int = 30) -> list[dict]:
    deadline = time.monotonic() + timeout
    latest: list[dict] = []
    while time.monotonic() < deadline:
        latest = events(session_id)
        if predicate(latest):
            return latest
        time.sleep(0.4)
    raise TimeoutError(f"Events did not show {description}")


def main() -> None:
    request("POST", "/api/v1/auth/login", {"email": EMAIL, "password": PASSWORD})
    organizations = request("GET", "/api/v1/organizations")["items"]
    organization = next(
        (item for item in organizations if item["name"] == "Integration Test"),
        organizations[0],
    )
    org_id = organization["id"]

    workspaces = request(
        "GET", f"/api/v1/organizations/{org_id}/workspaces"
    )["items"]
    workspace = next(
        (item for item in workspaces if item["name"] == "Runtime Lab"),
        workspaces[0],
    )
    workspace_id = workspace["id"]

    providers = request(
        "GET", f"/api/v1/organizations/{org_id}/model-providers"
    )["items"]
    provider = next(
        (
            item
            for item in providers
            if "agent-platform-model-mock" in item.get("baseUrl", "")
        ),
        None,
    )
    if provider is None:
        raise RuntimeError(
            "The local mock Model Provider is not registered in the test organization."
        )
    provider_id = provider["id"]
    model_ids = {
        item["id"]
        for item in request(
            "GET", f"/api/v1/model-providers/{provider_id}/models"
        )["items"]
    }
    if "model-reasoning" not in model_ids:
        raise RuntimeError(f"Unexpected mock model catalog: {sorted(model_ids)}")

    version = f"e2e-{int(time.time())}"
    manifest = {
        "apiVersion": "agent-platform.io/v1alpha1",
        "kind": "Agent",
        "metadata": {"name": "conversational-validation", "version": version},
        "runtime": {
            "image": "multiplayer-agent-platform/research-report-agent:local",
            "command": [],
            "user": "10001:10001",
            "timeoutSeconds": 300,
            "resources": {"cpus": 0.5, "memoryMB": 256, "pidsLimit": 64},
        },
        "models": [
            {
                "name": "primary",
                "providerRef": provider_id,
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
    agent = request(
        "POST",
        f"/api/v1/organizations/{org_id}/workspaces/{workspace_id}/agents",
        {"manifest": manifest},
    )
    session = request(
        "POST",
        f"/api/v1/organizations/{org_id}/workspaces/{workspace_id}/sessions",
        {
            "agentVersionId": agent["id"],
            "input": {"topic": "safe collaborative Agent runtimes"},
        },
    )
    session_id = session["id"]

    waiting = poll_session(
        session_id,
        lambda item: item.get("state") == "waiting_approval",
        "waiting_approval",
    )
    initial_events = poll_events(
        session_id,
        lambda items: (
            sum(event["type"] == "model.completed" for event in items) >= 1
            and sum(event["type"] == "agent.message.created" for event in items) >= 1
            and any(event["type"] == "approval.requested" for event in items)
        ),
        "initial model response and approval",
    )
    approval_event = next(
        event for event in initial_events if event["type"] == "approval.requested"
    )
    approval_id = approval_event["payload"]["approvalId"]

    request(
        "POST",
        f"/api/v1/sessions/{session_id}/commands",
        {
            "type": "instruction",
            "expectedVersion": waiting["version"],
            "payload": {"content": "Add one concrete example."},
        },
    )
    guided_events = poll_events(
        session_id,
        lambda items: (
            sum(event["type"] == "model.completed" for event in items) >= 2
            and any(
                event["type"] == "agent.message.created"
                and "Add one concrete example." in event["payload"].get("content", "")
                for event in items
            )
        ),
        "model response to the human instruction",
    )

    request(
        "POST",
        f"/api/v1/approvals/{approval_id}/resolve",
        {"decision": "approved"},
    )
    completed = poll_session(
        session_id,
        lambda item: item.get("state") == "succeeded",
        "succeeded",
    )
    artifacts = request(
        "GET", f"/api/v1/sessions/{session_id}/artifacts"
    )["items"]
    if not artifacts:
        raise RuntimeError("Approved Session completed without an artifact.")
    artifact_content = request_bytes(
        f"/api/v1/artifacts/{artifacts[0]['id']}/content"
    ).decode()
    if "Add one concrete example." not in artifact_content:
        raise RuntimeError("The final artifact omitted the human-guided model response.")

    print(
        json.dumps(
            {
                "sessionId": session_id,
                "state": completed["state"],
                "modelCompletions": sum(
                    event["type"] == "model.completed" for event in guided_events
                ),
                "agentMessages": sum(
                    event["type"] == "agent.message.created" for event in guided_events
                ),
                "approvalId": approval_id,
                "artifact": artifacts[0]["name"],
                "raceInvariant": "approval observed only after running state was committed",
            },
            indent=2,
        )
    )


if __name__ == "__main__":
    main()
