"""Drive a full OIDC authorization-code sign-in against the mock provider.

The mock signs real RS256 ID tokens with a committed test key, so the platform's
signature, issuer, audience, and nonce checks are genuinely exercised. Requires
the stack to run with OIDC_ISSUER pointed at the mock; run through run_all.py,
which skips this flow when single sign-on is not configured.
"""

from __future__ import annotations

import http.cookiejar
import json
import urllib.error
import urllib.parse
import urllib.request

import session_flow as api


EXPECTED_EMAIL = "sso-user@example.test"


class NoRedirect(urllib.request.HTTPRedirectHandler):
    """Follow the flow by hand so each hop can be asserted on."""

    def redirect_request(self, *_args):  # noqa: D102
        return None


def open_no_redirect(client, url: str):
    try:
        return client.open(urllib.request.Request(url), timeout=15)
    except urllib.error.HTTPError as error:
        return error


def main() -> None:
    config = api.request("GET", "/api/v1/auth/config")
    if not config.get("oidcEnabled"):
        raise RuntimeError("The stack is not running with single sign-on configured.")

    jar = http.cookiejar.CookieJar()
    client = urllib.request.build_opener(
        urllib.request.HTTPCookieProcessor(jar), NoRedirect()
    )

    # 1. Start: the platform must set a state cookie and redirect to the IdP.
    start = open_no_redirect(client, api.BASE_URL + "/api/v1/auth/oidc/start")
    if start.status != 302:
        raise RuntimeError(f"/auth/oidc/start returned {start.status}")
    authorize = start.headers["Location"]
    if "/oidc/authorize" not in authorize:
        raise RuntimeError(f"start did not redirect to the provider: {authorize}")

    query = urllib.parse.parse_qs(urllib.parse.urlparse(authorize).query)
    for required in ("state", "nonce", "code_challenge", "code_challenge_method"):
        if not query.get(required, [""])[0]:
            raise RuntimeError(f"the authorize redirect is missing {required}")
    if query["code_challenge_method"][0] != "S256":
        raise RuntimeError("PKCE is not using S256")
    if not any(cookie.name == "agent_platform_oidc" for cookie in jar):
        raise RuntimeError("no login state cookie was issued")

    # 2. The IdP approves and redirects back with a code.
    approved = open_no_redirect(client, authorize)
    if approved.status != 302:
        raise RuntimeError(f"the provider returned {approved.status}")
    callback = approved.headers["Location"]
    if "ssoError" in callback:
        raise RuntimeError(f"the provider refused the login: {callback}")

    # 3. Callback: exchange, verify, and establish the browser session.
    done = open_no_redirect(client, callback)
    if done.status != 302:
        raise RuntimeError(f"the callback returned {done.status}")
    if "ssoError" in done.headers["Location"]:
        reason = urllib.parse.parse_qs(
            urllib.parse.urlparse(done.headers["Location"]).query
        ).get("ssoError", [""])[0]
        raise RuntimeError(f"the sign-in was refused: {reason}")
    if not any(cookie.name == "agent_platform_session" for cookie in jar):
        raise RuntimeError("no session cookie was issued")

    with client.open(
        urllib.request.Request(api.BASE_URL + "/api/v1/me"), timeout=15
    ) as response:
        user = json.loads(response.read())["user"]
    if user["email"] != EXPECTED_EMAIL:
        raise RuntimeError(f"unexpected federated account: {user}")
    # A federated account must not inherit installation-wide privileges.
    if user["installationAdmin"]:
        raise RuntimeError("the federated account became an installation administrator")

    # 4. The state cookie is single use: replaying the callback must fail.
    replay = open_no_redirect(client, callback)
    if replay.status == 302 and "ssoError" not in replay.headers.get("Location", ""):
        raise RuntimeError("the authorization code was accepted twice")

    # 5. A second sign-in must reuse the same account, not create another.
    again_jar = http.cookiejar.CookieJar()
    again = urllib.request.build_opener(
        urllib.request.HTTPCookieProcessor(again_jar), NoRedirect()
    )
    started = open_no_redirect(again, api.BASE_URL + "/api/v1/auth/oidc/start")
    approved = open_no_redirect(again, started.headers["Location"])
    open_no_redirect(again, approved.headers["Location"])
    with again.open(
        urllib.request.Request(api.BASE_URL + "/api/v1/me"), timeout=15
    ) as response:
        repeat = json.loads(response.read())["user"]
    if repeat["id"] != user["id"]:
        raise RuntimeError("a repeat sign-in created a second account")

    print(
        json.dumps(
            {
                "userId": user["id"],
                "email": user["email"],
                "pkce": "S256",
                "idTokenVerification": "passed",
                "codeReplayRejected": "passed",
                "repeatSignInReusedAccount": "passed",
            },
            indent=2,
        )
    )


if __name__ == "__main__":
    main()
