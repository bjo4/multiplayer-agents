"""A stub OTLP/HTTP collector for the end-to-end suite.

Accepts the span exports both binaries send and keeps them in memory, so a flow
can ask what was actually recorded. It is not a tracing backend: there is no
storage, no sampling, and no query language beyond "give me everything".

    POST /v1/traces   the OTLP/HTTP JSON endpoint the platform exports to
    GET  /spans       everything received, flattened, for the test to assert on
    DELETE /spans     forget everything, so a flow can start from a clean slate
"""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = 4318

_lock = threading.Lock()
_spans: list[dict] = []


def flatten(payload: dict) -> list[dict]:
    """Pull spans out of the OTLP envelope, keeping the service they came from.

    The service name lives on the resource rather than the span, and it is the
    thing that proves a trace crossed a process, so it is copied down onto each
    span here.
    """
    flattened = []
    for resource_spans in payload.get("resourceSpans", []):
        service = ""
        for attribute in resource_spans.get("resource", {}).get("attributes", []):
            if attribute.get("key") == "service.name":
                service = attribute.get("value", {}).get("stringValue", "")
        for scope_spans in resource_spans.get("scopeSpans", []):
            for span in scope_spans.get("spans", []):
                attributes = {}
                for attribute in span.get("attributes", []):
                    value = attribute.get("value", {})
                    attributes[attribute["key"]] = (
                        value.get("stringValue")
                        or value.get("intValue")
                        or value.get("boolValue")
                    )
                flattened.append(
                    {
                        "service": service,
                        "name": span.get("name", ""),
                        "traceId": span.get("traceId", ""),
                        "spanId": span.get("spanId", ""),
                        "parentSpanId": span.get("parentSpanId", ""),
                        "kind": span.get("kind"),
                        "attributes": attributes,
                        "status": span.get("status"),
                    }
                )
    return flattened


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args) -> None:  # noqa: D102 - quiet by default
        pass

    def _respond(self, status: int, body: bytes = b"{}") -> None:
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self) -> None:
        if self.path.rstrip("/") != "/v1/traces":
            self._respond(404)
            return
        length = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(length)
        try:
            payload = json.loads(raw)
        except json.JSONDecodeError:
            self._respond(400, b'{"error":"not json"}')
            return
        with _lock:
            _spans.extend(flatten(payload))
        self._respond(200)

    def do_GET(self) -> None:
        if self.path.rstrip("/") not in ("/spans", ""):
            self._respond(404)
            return
        with _lock:
            body = json.dumps({"items": list(_spans)}).encode()
        self._respond(200, body)

    def do_DELETE(self) -> None:
        if self.path.rstrip("/") != "/spans":
            self._respond(404)
            return
        with _lock:
            _spans.clear()
        self._respond(200)


def main() -> None:
    server = ThreadingHTTPServer(("0.0.0.0", PORT), Handler)
    print(f"trace collector listening on {PORT}", flush=True)
    server.serve_forever()


if __name__ == "__main__":
    main()
