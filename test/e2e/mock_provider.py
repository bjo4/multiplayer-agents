"""Tiny OpenAI-compatible Provider used by local end-to-end tests."""

import json
import queue
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


API_KEY = "test-provider-key-not-production"
MCP_API_KEY = "test-mcp-key-not-production"

# Replies posted to /mcp/messages, waiting to be delivered on the SSE stream.
SSE_REPLIES: "queue.Queue[str]" = queue.Queue()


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

    def do_POST(self) -> None:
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
