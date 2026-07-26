"""Exercise organization management, audit, handoff, and checkpoint APIs."""

from __future__ import annotations

import http.cookiejar
import json
import time
import urllib.parse
import urllib.request

import session_flow as api


def accept_invitation(url: str, email: str, name: str) -> dict:
    token = urllib.parse.parse_qs(urllib.parse.urlparse(url).query)["token"][0]
    client = urllib.request.build_opener(
        urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar())
    )
    request = urllib.request.Request(
        f"{api.BASE_URL}/api/v1/invitations/{urllib.parse.quote(token)}/accept",
        data=json.dumps(
            {
                "email": email,
                "name": name,
                "password": "management-e2e-password",
            }
        ).encode(),
        method="POST",
        headers={"Accept": "application/json", "Content-Type": "application/json"},
    )
    with client.open(request, timeout=15) as response:
        return json.loads(response.read())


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
    email = f"management-e2e-{suffix}@example.test"
    invited = api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/invitations",
        {"email": email, "role": "member"},
    )
    accepted = accept_invitation(
        invited["acceptUrl"],
        email,
        f"Management E2E {suffix}",
    )
    member_id = accepted["user"]["id"]
    members = api.request(
        "GET", f"/api/v1/organizations/{org_id}/members"
    )["items"]
    if not any(item["userId"] == member_id for item in members):
        raise RuntimeError("Accepted invitation did not create an organization member.")

    agents = api.request(
        "GET",
        f"/api/v1/organizations/{org_id}/workspaces/{workspace_id}/agents",
    )["items"]
    agent = next(
        item
        for item in agents
        if item["manifest"]["collaboration"].get("allowHandoff")
    )
    session = api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/workspaces/{workspace_id}/sessions",
        {
            "agentVersionId": agent["id"],
            "input": {"topic": "management handoff validation"},
        },
    )
    session_id = session["id"]
    for _ in range(6):
        current = api.request("GET", f"/api/v1/sessions/{session_id}")
        try:
            handed_off = api.request(
                "POST",
                f"/api/v1/sessions/{session_id}/handoff",
                {
                    "controllerUserId": member_id,
                    "expectedVersion": current["version"],
                },
            )["session"]
            break
        except RuntimeError as error:
            if "409" not in str(error):
                raise
            time.sleep(0.2)
    else:
        raise RuntimeError("Could not hand off the validation Session.")
    if handed_off["controllerUserId"] != member_id:
        raise RuntimeError("Session controller was not transferred.")

    checkpoints = api.request(
        "GET", f"/api/v1/sessions/{session_id}/checkpoints"
    )
    if "items" not in checkpoints:
        raise RuntimeError("Checkpoint list response is malformed.")

    current = api.request("GET", f"/api/v1/sessions/{session_id}")
    if current["state"] not in {"succeeded", "failed", "cancelled"}:
        api.request(
            "POST",
            f"/api/v1/sessions/{session_id}/commands",
            {
                "type": "cancel",
                "expectedVersion": current["version"],
                "payload": {},
            },
        )

    audit = api.request(
        "GET", f"/api/v1/organizations/{org_id}/audit?limit=100"
    )["items"]
    actions = {item["action"] for item in audit}
    expected = {"invitation.created", "invitation.accepted", "session.handoff"}
    if not expected.issubset(actions):
        raise RuntimeError(f"Audit log is missing actions: {expected - actions}")

    print(
        json.dumps(
            {
                "memberId": member_id,
                "sessionId": session_id,
                "members": len(members),
                "handoff": "passed",
                "audit": "passed",
                "checkpoints": "passed",
            },
            indent=2,
        )
    )


if __name__ == "__main__":
    main()
