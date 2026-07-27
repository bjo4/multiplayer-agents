"""Tiny OpenAI-compatible Provider used by local end-to-end tests."""

import json
from http.server import BaseHTTPRequestHandler, HTTPServer


API_KEY = "test-provider-key-not-production"


class Handler(BaseHTTPRequestHandler):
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

    def do_POST(self) -> None:
        if self.path == "/mcp":
            length = int(self.headers.get("Content-Length", "0"))
            request = json.loads(self.rfile.read(length) or b"{}")
            params = request.get("params", {})
            self.send_json(
                200,
                {
                    "jsonrpc": "2.0",
                    "id": request.get("id"),
                    "result": {
                        "content": [
                            {
                                "type": "text",
                                "text": "MCP echo: "
                                + json.dumps(
                                    params.get("arguments", {}),
                                    sort_keys=True,
                                ),
                            }
                        ]
                    },
                },
            )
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
    HTTPServer(("0.0.0.0", 8000), Handler).serve_forever()
