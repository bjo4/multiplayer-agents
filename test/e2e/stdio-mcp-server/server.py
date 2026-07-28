"""Minimal MCP stdio server used by the end-to-end suite.

Speaks newline-delimited JSON-RPC on stdin/stdout: initialize, then tools/call
for a single `echo` tool. It deliberately refuses tools/call before initialize
so the run proves the platform performs the handshake.

The echoed payload reports whether MCP_CREDENTIAL was injected, which is how
the flow verifies credential delivery without printing the value.
"""

import json
import os
import sys


TOOL = "echo"


def write(message: dict) -> None:
    sys.stdout.write(json.dumps(message) + "\n")
    sys.stdout.flush()


def error(request_id, code: int, message: str) -> None:
    write({"jsonrpc": "2.0", "id": request_id, "error": {"code": code, "message": message}})


def main() -> None:
    initialized = False
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        try:
            request = json.loads(line)
        except json.JSONDecodeError:
            continue

        method = request.get("method")
        request_id = request.get("id")

        if method == "initialize":
            write(
                {
                    "jsonrpc": "2.0",
                    "id": request_id,
                    "result": {
                        "protocolVersion": "2024-11-05",
                        "capabilities": {"tools": {}},
                        "serverInfo": {"name": "e2e-stdio-echo", "version": "0.1.0"},
                    },
                }
            )
            continue

        if method == "notifications/initialized":
            initialized = True
            continue

        if method == "tools/call":
            if not initialized:
                error(request_id, -32002, "tools/call arrived before initialization")
                continue
            params = request.get("params") or {}
            if params.get("name") != TOOL:
                error(request_id, -32601, f"unknown tool {params.get('name')!r}")
                continue
            payload = {
                "arguments": params.get("arguments") or {},
                # The value itself is never echoed.
                "credentialPresent": bool(os.environ.get("MCP_CREDENTIAL")),
                "declaredEnv": os.environ.get("E2E_DECLARED", ""),
            }
            write(
                {
                    "jsonrpc": "2.0",
                    "id": request_id,
                    "result": {
                        "content": [
                            {
                                "type": "text",
                                "text": "stdio echo: " + json.dumps(payload, sort_keys=True),
                            }
                        ]
                    },
                }
            )
            continue

        if request_id is not None:
            error(request_id, -32601, f"unsupported method {method!r}")


if __name__ == "__main__":
    main()
