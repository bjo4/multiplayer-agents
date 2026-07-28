"""Create the fixture organization, workspace, and mock Provider for e2e flows.

The script is idempotent: it can be re-run against an already seeded stack and
will reuse whatever already exists.
"""

from __future__ import annotations

import json
import os
import time
import urllib.error
import urllib.request

import session_flow as api


ORGANIZATION = "Integration Test"
WORKSPACE = "Runtime Lab"
SECRET_NAME = "Mock provider key"
PROVIDER_NAME = "Local mock provider"
PROVIDER_BASE_URL = os.environ.get(
    "AGENT_PLATFORM_MOCK_BASE_URL", "http://agent-platform-model-mock:8000/v1"
)
PROVIDER_KEY = "test-provider-key-not-production"


def wait_for_api(timeout: int = 120) -> None:
    """Block until the API answers.

    `/readyz` is deliberately not proxied to the browser origin, so this probes
    an unauthenticated API route instead. Any HTTP status — including the
    expected 401 — proves the Control Plane is serving; only transport errors
    mean it is not up yet.
    """
    deadline = time.monotonic() + timeout
    last: Exception | None = None
    while time.monotonic() < deadline:
        try:
            urllib.request.urlopen(f"{api.BASE_URL}/api/v1/me", timeout=5).close()
            return
        except urllib.error.HTTPError:
            return
        except (OSError, urllib.error.URLError) as error:
            last = error
            time.sleep(1)
    raise TimeoutError(f"Control Plane never became reachable: {last}")


def ensure_account() -> None:
    """Bootstrap the installation owner, or sign in when one already exists."""
    try:
        api.request(
            "POST",
            "/api/v1/bootstrap",
            {"email": api.EMAIL, "name": "Integration Owner", "password": api.PASSWORD},
        )
        return
    except RuntimeError:
        # The installation is already bootstrapped; fall through to login.
        pass
    api.request("POST", "/api/v1/auth/login", {"email": api.EMAIL, "password": api.PASSWORD})


def listing(path: str) -> list[dict]:
    """Return a collection. The `or []` guards a regression, not current behavior."""
    return api.request("GET", path).get("items") or []


def ensure_organization() -> str:
    items = listing("/api/v1/organizations")
    for item in items:
        if item["name"] == ORGANIZATION:
            return item["id"]
    return api.request("POST", "/api/v1/organizations", {"name": ORGANIZATION})["id"]


def ensure_workspace(org_id: str) -> str:
    items = listing(f"/api/v1/organizations/{org_id}/workspaces")
    for item in items:
        if item["name"] == WORKSPACE:
            return item["id"]
    return api.request(
        "POST", f"/api/v1/organizations/{org_id}/workspaces", {"name": WORKSPACE}
    )["id"]


def ensure_secret(org_id: str) -> str:
    items = listing(f"/api/v1/organizations/{org_id}/secrets")
    for item in items:
        if item["name"] == SECRET_NAME:
            return item["id"]
    return api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/secrets",
        {
            "name": SECRET_NAME,
            "description": "End-to-end fixture credential. Not a real key.",
            "value": PROVIDER_KEY,
        },
    )["id"]


def ensure_provider(org_id: str, secret_id: str) -> str:
    items = listing(f"/api/v1/organizations/{org_id}/model-providers")
    for item in items:
        if "agent-platform-model-mock" in item.get("baseUrl", ""):
            return item["id"]
    return api.request(
        "POST",
        f"/api/v1/organizations/{org_id}/model-providers",
        {"name": PROVIDER_NAME, "baseUrl": PROVIDER_BASE_URL, "secretId": secret_id},
    )["id"]


def main() -> None:
    wait_for_api()
    ensure_account()
    org_id = ensure_organization()
    workspace_id = ensure_workspace(org_id)
    secret_id = ensure_secret(org_id)
    provider_id = ensure_provider(org_id, secret_id)

    models = {
        item["id"] for item in listing(f"/api/v1/model-providers/{provider_id}/models")
    }
    if "model-reasoning" not in models:
        raise RuntimeError(
            f"The mock Provider is not reachable from the Control Plane; catalog was {sorted(models)}"
        )

    print(
        json.dumps(
            {
                "organizationId": org_id,
                "workspaceId": workspace_id,
                "secretId": secret_id,
                "providerId": provider_id,
                "models": sorted(models),
            },
            indent=2,
        )
    )


if __name__ == "__main__":
    main()
