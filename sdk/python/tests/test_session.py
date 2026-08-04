import asyncio
import json

from agent_platform import Session
import agent_platform.session as session_module


def test_environment(monkeypatch):
    monkeypatch.setenv("AGENT_PLATFORM_AGENT_URL", "ws://example.test/connect")
    monkeypatch.setenv("AGENT_PLATFORM_AGENT_TOKEN", "token")
    monkeypatch.setenv("AGENT_PLATFORM_SESSION_ID", "session")
    monkeypatch.setenv("AGENT_PLATFORM_SESSION_INPUT", json.dumps({"topic": "MCP"}))

    session = Session.from_environment()

    assert session.id == "session"
    assert session.input == {"topic": "MCP"}


def test_restored_checkpoint_from_environment(monkeypatch, tmp_path):
    checkpoint = tmp_path / "checkpoint"
    checkpoint.write_bytes(b"saved state")
    monkeypatch.setenv("AGENT_PLATFORM_AGENT_URL", "ws://example.test/connect")
    monkeypatch.setenv("AGENT_PLATFORM_AGENT_TOKEN", "token")
    monkeypatch.setenv("AGENT_PLATFORM_SESSION_ID", "session")
    monkeypatch.setenv("AGENT_PLATFORM_CHECKPOINT_PATH", str(checkpoint))
    monkeypatch.setenv("AGENT_PLATFORM_CHECKPOINT_FORMAT", "application/json")
    monkeypatch.setenv("AGENT_PLATFORM_CHECKPOINT_ID", "checkpoint-1")

    session = Session.from_environment()

    assert session.checkpoint_id == "checkpoint-1"
    assert session.checkpoint_format == "application/json"
    assert session.restored_checkpoint() == b"saved state"


def test_model_gateway_url(monkeypatch):
    monkeypatch.setenv("AGENT_PLATFORM_AGENT_URL", "ws://control.test/agent/v1/sessions/s/connect")
    monkeypatch.setenv("AGENT_PLATFORM_MODEL_URL", "http://control.test/agent/v1/sessions/s/models")
    monkeypatch.setenv("AGENT_PLATFORM_AGENT_TOKEN", "token")
    monkeypatch.setenv("AGENT_PLATFORM_SESSION_ID", "s")

    session = Session.from_environment()

    assert session._gateway_model_url("primary") == (
        "http://control.test/agent/v1/sessions/s/models/primary/chat/completions"
    )
    assert session._mcp_url("server id", "search/docs") == (
        "http://control.test/agent/v1/sessions/s/mcp/server%20id/"
        "tools/search%2Fdocs"
    )


class FakeConnection:
    def __init__(self, disconnect_message: bool = False):
        self.disconnect_message = disconnect_message
        self.incoming = asyncio.Queue()
        self.sent = []

    def __aiter__(self):
        return self

    async def __anext__(self):
        item = await self.incoming.get()
        if isinstance(item, Exception):
            raise item
        return item

    async def send(self, frame):
        message = json.loads(frame)
        self.sent.append(message)
        if message["kind"] == "command_ack":
            return
        if message["type"] == "agent.message.created" and self.disconnect_message:
            self.disconnect_message = False
            await self.incoming.put(ConnectionError("connection dropped before ack"))
            return
        await self.incoming.put(
            json.dumps(
                {
                    "kind": "ack",
                    "clientEventId": message["clientEventId"],
                    "event": {"eventId": message["clientEventId"]},
                }
            )
        )

    async def close(self):
        return None


async def test_unacknowledged_event_is_resent_after_reconnect(monkeypatch):
    first = FakeConnection(disconnect_message=True)
    second = FakeConnection()
    connections = [first, second]

    async def fake_connect(*_args, **_kwargs):
        return connections.pop(0)

    monkeypatch.setattr(session_module, "connect", fake_connect)
    session = Session("ws://control.test/connect", "token", "session")
    await session.connect()
    result = await session.message("survive reconnect")
    await session.close()

    first_message = next(
        item for item in first.sent if item["type"] == "agent.message.created"
    )
    second_message = next(
        item for item in second.sent if item["type"] == "agent.message.created"
    )
    assert first_message["clientEventId"] == second_message["clientEventId"]
    assert result["eventId"] == first_message["clientEventId"]


async def test_next_command_acknowledges_durable_delivery(monkeypatch):
    connection = FakeConnection()

    async def fake_connect(*_args, **_kwargs):
        return connection

    monkeypatch.setattr(session_module, "connect", fake_connect)
    session = Session("ws://control.test/connect", "token", "session")
    await session.connect()
    await connection.incoming.put(
        json.dumps(
            {
                "kind": "command",
                "command": {
                    "id": "command-1",
                    "type": "instruction",
                    "payload": {"content": "continue"},
                    "actor": {"type": "user", "id": "user"},
                },
            }
        )
    )
    command = await session.next_command(timeout=1)
    await session.close()

    assert command.id == "command-1"
    assert any(
        item == {"kind": "command_ack", "commandId": "command-1"}
        for item in connection.sent
    )


async def test_approval_wait_defers_unrelated_command_without_early_ack(monkeypatch):
    connection = FakeConnection()

    async def fake_connect(*_args, **_kwargs):
        return connection

    monkeypatch.setattr(session_module, "connect", fake_connect)
    session = Session("ws://control.test/connect", "token", "session")
    await session.connect()
    await connection.incoming.put(
        json.dumps(
            {
                "kind": "command",
                "command": {
                    "id": "instruction-1",
                    "type": "instruction",
                    "payload": {"content": "do this next"},
                },
            }
        )
    )
    await connection.incoming.put(
        json.dumps(
            {
                "kind": "command",
                "command": {
                    "id": "approval-1",
                    "type": "approval.result",
                    "payload": {
                        "approvalId": "requested-approval",
                        "decision": "approved",
                    },
                },
            }
        )
    )

    assert await session._wait_for_approval("requested-approval") is True
    assert {"kind": "command_ack", "commandId": "approval-1"} in connection.sent
    assert {"kind": "command_ack", "commandId": "instruction-1"} not in connection.sent

    command = await session.next_command(timeout=1)
    await session.close()

    assert command.id == "instruction-1"
    assert {"kind": "command_ack", "commandId": "instruction-1"} in connection.sent


TRACEPARENT = "00-0102030405060708090a0b0c0d0e0f10-aabbccddeeff0011-01"


def test_traceparent_is_read_from_the_environment(monkeypatch):
    monkeypatch.setenv("AGENT_PLATFORM_AGENT_URL", "ws://example.test/connect")
    monkeypatch.setenv("AGENT_PLATFORM_AGENT_TOKEN", "token")
    monkeypatch.setenv("AGENT_PLATFORM_SESSION_ID", "session")
    monkeypatch.setenv("TRACEPARENT", TRACEPARENT)

    session = Session.from_environment()

    assert session.traceparent == TRACEPARENT
    headers = session._headers()
    assert headers["traceparent"] == TRACEPARENT
    assert headers["Authorization"] == "Bearer token"


def test_headers_omit_traceparent_when_tracing_is_off(monkeypatch):
    monkeypatch.delenv("TRACEPARENT", raising=False)
    monkeypatch.setenv("AGENT_PLATFORM_AGENT_URL", "ws://example.test/connect")
    monkeypatch.setenv("AGENT_PLATFORM_AGENT_TOKEN", "token")
    monkeypatch.setenv("AGENT_PLATFORM_SESSION_ID", "session")

    session = Session.from_environment()

    assert session.traceparent is None
    assert "traceparent" not in session._headers()


def test_an_empty_traceparent_is_treated_as_absent(monkeypatch):
    # The runtime always sets the variable; it is empty when the installation
    # has no collector, and an empty header would be rejected as malformed.
    monkeypatch.setenv("AGENT_PLATFORM_AGENT_URL", "ws://example.test/connect")
    monkeypatch.setenv("AGENT_PLATFORM_AGENT_TOKEN", "token")
    monkeypatch.setenv("AGENT_PLATFORM_SESSION_ID", "session")
    monkeypatch.setenv("TRACEPARENT", "")

    session = Session.from_environment()

    assert session.traceparent is None
    assert "traceparent" not in session._headers()


def test_headers_keep_the_caller_supplied_ones(monkeypatch):
    session = Session(
        url="ws://example.test/connect",
        token="token",
        session_id="session",
        traceparent=TRACEPARENT,
    )

    headers = session._headers(**{"Content-Type": "application/json"})

    assert headers["Content-Type"] == "application/json"
    assert headers["traceparent"] == TRACEPARENT
