"""Tiny OpenAI-compatible Provider used by local end-to-end tests."""

import base64
import hashlib
import json
import os
import queue
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import idp_key


API_KEY = "test-provider-key-not-production"
MCP_API_KEY = "test-mcp-key-not-production"

# Replies posted to /mcp/messages, waiting to be delivered on the SSE stream.
SSE_REPLIES: "queue.Queue[str]" = queue.Queue()

# --- OIDC identity provider -------------------------------------------------
#
# Just enough of an IdP to drive the authorization-code + PKCE flow. It signs
# real RS256 tokens using a committed test key, so the platform's ID token
# verification is genuinely exercised rather than stubbed out.

OIDC_ISSUER = os.environ.get("MOCK_ISSUER", "http://agent-platform-model-mock:8000")
# The authorization endpoint is browser-facing, so it is advertised on the
# published host port; the back-channel token and JWKS endpoints stay on the
# internal service name. Real providers may likewise split these hosts.
OIDC_BROWSER_BASE = os.environ.get("MOCK_BROWSER_BASE", "http://localhost:8001")
OIDC_CLIENT_ID = "agent-platform-e2e"
OIDC_CLIENT_SECRET = "e2e-oidc-client-secret"
OIDC_SUBJECT = "e2e-subject-1"
OIDC_EMAIL = os.environ.get("MOCK_OIDC_EMAIL", "sso-user@example.test")
OIDC_NAME = "SSO Person"
OIDC_EMAIL_VERIFIED = True

# Authorization codes issued by /oidc/authorize, keyed to their PKCE challenge.
OIDC_CODES: dict[str, dict] = {}


def b64url(raw: bytes) -> str:
    return base64.urlsafe_b64encode(raw).rstrip(b"=").decode()


def int_to_b64url(value: int) -> str:
    return b64url(value.to_bytes((value.bit_length() + 7) // 8, "big"))


def rs256_sign(message: bytes) -> bytes:
    """PKCS#1 v1.5 over SHA-256, done by hand to avoid a crypto dependency."""
    digest = hashlib.sha256(message).digest()
    # DigestInfo prefix for SHA-256 from RFC 8017.
    prefix = bytes.fromhex("3031300d060960864801650304020105000420")
    encoded = prefix + digest
    size = (idp_key.N.bit_length() + 7) // 8
    padding = b"\xff" * (size - len(encoded) - 3)
    block = b"\x00\x01" + padding + b"\x00" + encoded
    signature = pow(int.from_bytes(block, "big"), idp_key.D, idp_key.N)
    return signature.to_bytes(size, "big")


def issue_id_token(nonce: str, now: int) -> str:
    header = {"alg": "RS256", "typ": "JWT", "kid": idp_key.KID}
    claims = {
        "iss": OIDC_ISSUER,
        "sub": OIDC_SUBJECT,
        "aud": OIDC_CLIENT_ID,
        "exp": now + 300,
        "iat": now,
        "nonce": nonce,
        "email": OIDC_EMAIL,
        "email_verified": OIDC_EMAIL_VERIFIED,
        "name": OIDC_NAME,
    }
    signing_input = (
        b64url(json.dumps(header).encode()) + "." + b64url(json.dumps(claims).encode())
    )
    return signing_input + "." + b64url(rs256_sign(signing_input.encode()))


def mcp_result(request: dict) -> dict:
    params = request.get("params", {})
    return {
        "jsonrpc": "2.0",
        "id": request.get("id"),
        "result": {
            "content": [
                {
                    "type": "text",
                    "text": "MCP echo: "
                    + json.dumps(params.get("arguments", {}), sort_keys=True),
                }
            ]
        },
    }


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def authorized(self) -> bool:
        return self.headers.get("Authorization") == f"Bearer {API_KEY}"

    def send_json(self, status: int, payload: dict) -> None:
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self) -> None:
        if self.path == "/egress":
            self.send_json(200, {"egress": "allowed"})
            return
        if self.path == "/mcp/sse":
            self.serve_sse()
            return
        if self.path == "/.well-known/openid-configuration":
            self.send_json(
                200,
                {
                    "issuer": OIDC_ISSUER,
                    "authorization_endpoint": OIDC_BROWSER_BASE + "/oidc/authorize",
                    "token_endpoint": OIDC_ISSUER + "/oidc/token",
                    "jwks_uri": OIDC_ISSUER + "/oidc/jwks",
                    "response_types_supported": ["code"],
                    "subject_types_supported": ["public"],
                    "id_token_signing_alg_values_supported": ["RS256"],
                    "code_challenge_methods_supported": ["S256"],
                },
            )
            return
        if self.path == "/oidc/jwks":
            self.send_json(
                200,
                {
                    "keys": [
                        {
                            "kty": "RSA",
                            "use": "sig",
                            "alg": "RS256",
                            "kid": idp_key.KID,
                            "n": int_to_b64url(idp_key.N),
                            "e": int_to_b64url(idp_key.E),
                        }
                    ]
                },
            )
            return
        if self.path.startswith("/oidc/authorize"):
            self.serve_authorize()
            return
        if not self.authorized():
            self.send_json(401, {"error": "unauthorized"})
            return
        if self.path != "/v1/models":
            self.send_json(404, {"error": "not found"})
            return
        self.send_json(
            200,
            {
                "data": [
                    {"id": "model-fast", "owned_by": "local"},
                    {"id": "model-reasoning", "owned_by": "local"},
                ]
            },
        )

    def serve_sse(self) -> None:
        """HTTP+SSE transport: advertise the message endpoint, then relay replies."""
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.send_header("Connection", "keep-alive")
        self.end_headers()
        self.wfile.write(b"event: endpoint\ndata: /mcp/messages\n\n")
        self.wfile.flush()
        try:
            body = SSE_REPLIES.get(timeout=30)
        except queue.Empty:
            return
        self.wfile.write(f"event: message\ndata: {body}\n\n".encode())
        self.wfile.flush()

    def read_json(self) -> dict:
        length = int(self.headers.get("Content-Length", "0"))
        return json.loads(self.rfile.read(length) or b"{}")

    def serve_authorize(self) -> None:
        """Approve the login immediately and redirect back with a code."""
        query = urllib.parse.parse_qs(urllib.parse.urlparse(self.path).query)
        redirect_uri = query.get("redirect_uri", [""])[0]
        state = query.get("state", [""])[0]
        code = b64url(os.urandom(18))
        OIDC_CODES[code] = {
            "nonce": query.get("nonce", [""])[0],
            "challenge": query.get("code_challenge", [""])[0],
            "redirect_uri": redirect_uri,
        }
        location = redirect_uri + "?" + urllib.parse.urlencode({"code": code, "state": state})
        self.send_response(302)
        self.send_header("Location", location)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def serve_token(self) -> None:
        length = int(self.headers.get("Content-Length", "0"))
        form = urllib.parse.parse_qs(self.rfile.read(length).decode())

        # The client authenticates with HTTP Basic; both halves are URL encoded.
        header = self.headers.get("Authorization", "")
        if not header.startswith("Basic "):
            self.send_json(401, {"error": "invalid_client"})
            return
        decoded = base64.b64decode(header.removeprefix("Basic ")).decode()
        client_id, _, client_secret = decoded.partition(":")
        if (
            urllib.parse.unquote(client_id) != OIDC_CLIENT_ID
            or urllib.parse.unquote(client_secret) != OIDC_CLIENT_SECRET
        ):
            self.send_json(401, {"error": "invalid_client"})
            return

        code = form.get("code", [""])[0]
        record = OIDC_CODES.pop(code, None)
        if record is None:
            self.send_json(400, {"error": "invalid_grant"})
            return
        # PKCE: the verifier must hash to the challenge sent at authorize time.
        verifier = form.get("code_verifier", [""])[0]
        expected = b64url(hashlib.sha256(verifier.encode()).digest())
        if not verifier or expected != record["challenge"]:
            self.send_json(400, {"error": "invalid_grant", "error_description": "PKCE mismatch"})
            return
        if form.get("redirect_uri", [""])[0] != record["redirect_uri"]:
            self.send_json(400, {"error": "invalid_grant", "error_description": "redirect mismatch"})
            return

        import time as _time

        self.send_json(
            200,
            {
                "access_token": "mock-access-token",
                "token_type": "Bearer",
                "expires_in": 300,
                "id_token": issue_id_token(record["nonce"], int(_time.time())),
            },
        )

    def do_POST(self) -> None:
        if self.path == "/oidc/token":
            self.serve_token()
            return
        # Streamable HTTP: the reply rides on the POST response itself.
        if self.path == "/mcp":
            self.send_json(200, mcp_result(self.read_json()))
            return
        # HTTP+SSE: the reply is queued for the open event stream. This route
        # requires its own credential so the e2e run proves the Control Plane
        # attaches the registered MCP secret.
        if self.path == "/mcp/messages":
            if self.headers.get("Authorization") != f"Bearer {MCP_API_KEY}":
                self.send_json(401, {"error": "mcp unauthorized"})
                return
            SSE_REPLIES.put(json.dumps(mcp_result(self.read_json())))
            self.send_json(202, {"accepted": True})
            return
        if not self.authorized():
            self.send_json(401, {"error": "unauthorized"})
            return
        if self.path != "/v1/chat/completions":
            self.send_json(404, {"error": "not found"})
            return
        length = int(self.headers.get("Content-Length", "0"))
        request = json.loads(self.rfile.read(length) or b"{}")
        user_messages = [
            str(message.get("content", ""))
            for message in request.get("messages", [])
            if message.get("role") == "user"
        ]
        content = "Mock model reply: " + (
            user_messages[-1] if user_messages else "ready"
        )
        self.send_json(
            200,
            {
                "id": "mock-completion",
                "object": "chat.completion",
                "model": request.get("model"),
                "choices": [
                    {
                        "index": 0,
                        "message": {"role": "assistant", "content": content},
                        "finish_reason": "stop",
                    }
                ],
            },
        )

    def log_message(self, _format: str, *_args: object) -> None:
        return


if __name__ == "__main__":
    # Threaded: the SSE stream stays open while the message POST is served.
    ThreadingHTTPServer(("0.0.0.0", 8000), Handler).serve_forever()
