from __future__ import annotations

import asyncio
import json
import os
import uuid
from collections import deque
from dataclasses import dataclass
from pathlib import Path
from typing import Any
from urllib.error import HTTPError
from urllib.parse import quote, urlparse, urlunparse
from urllib.request import Request, urlopen

from websockets.asyncio.client import ClientConnection, connect


@dataclass(frozen=True)
class Command:
    id: str
    type: str
    payload: dict[str, Any]
    actor: dict[str, Any]


class Session:
    def __init__(
        self,
        url: str,
        token: str,
        session_id: str,
        input_data: dict[str, Any] | None = None,
        model_url: str | None = None,
        checkpoint_path: str | None = None,
        checkpoint_format: str | None = None,
        checkpoint_id: str | None = None,
        traceparent: str | None = None,
    ) -> None:
        self.url = url
        self.token = token
        self.id = session_id
        self.input = input_data or {}
        self.model_url = model_url
        self.checkpoint_path = Path(checkpoint_path) if checkpoint_path else None
        self.checkpoint_format = checkpoint_format
        self.checkpoint_id = checkpoint_id
        # W3C trace context of the request that created this Session. Sent on
        # every call back to the Control Plane so the Agent's work joins that
        # trace rather than appearing as unrelated traffic. Absent when the
        # installation has no trace collector configured.
        self.traceparent = traceparent or None
        self._connection: ClientConnection | None = None
        self._reader_task: asyncio.Task[None] | None = None
        self._reconnect_task: asyncio.Task[None] | None = None
        self._pending: dict[
            str, tuple[asyncio.Future[dict[str, Any]], str]
        ] = {}
        self._commands: asyncio.Queue[Command] = asyncio.Queue()
        self._deferred_commands: deque[Command] = deque()
        self._command_ids: set[str] = set()
        self._connect_lock = asyncio.Lock()
        self._connected = asyncio.Event()
        self._closed = False
        self._started = False

    @classmethod
    def from_environment(cls) -> "Session":
        try:
            input_data = json.loads(os.environ.get("AGENT_PLATFORM_SESSION_INPUT", "{}"))
        except json.JSONDecodeError as error:
            raise RuntimeError("AGENT_PLATFORM_SESSION_INPUT is not valid JSON") from error
        return cls(
            url=os.environ["AGENT_PLATFORM_AGENT_URL"],
            token=os.environ["AGENT_PLATFORM_AGENT_TOKEN"],
            session_id=os.environ["AGENT_PLATFORM_SESSION_ID"],
            input_data=input_data,
            model_url=os.environ.get("AGENT_PLATFORM_MODEL_URL"),
            checkpoint_path=os.environ.get("AGENT_PLATFORM_CHECKPOINT_PATH"),
            checkpoint_format=os.environ.get("AGENT_PLATFORM_CHECKPOINT_FORMAT"),
            checkpoint_id=os.environ.get("AGENT_PLATFORM_CHECKPOINT_ID"),
            traceparent=os.environ.get("TRACEPARENT"),
        )

    def _headers(self, **extra: str) -> dict[str, str]:
        """Headers common to every call back to the Control Plane."""
        headers = {"Authorization": f"Bearer {self.token}", **extra}
        if self.traceparent:
            headers["traceparent"] = self.traceparent
        return headers

    def restored_checkpoint(self) -> bytes | None:
        """Return restored checkpoint bytes when this Session was forked from one."""
        if self.checkpoint_path is None:
            return None
        return self.checkpoint_path.read_bytes()

    async def __aenter__(self) -> "Session":
        await self.connect()
        return self

    async def __aexit__(self, exc_type: object, exc: BaseException | None, traceback: object) -> None:
        if exc is not None:
            try:
                await self.fail(str(exc))
            except Exception:
                pass
        await self.close()

    async def connect(self) -> None:
        self._closed = False
        await self._open_connection()
        if not self._started:
            self._started = True
            await self.emit("session.started", {"input": self.input})

    async def close(self) -> None:
        self._closed = True
        self._connected.clear()
        if self._reconnect_task is not None:
            self._reconnect_task.cancel()
            try:
                await self._reconnect_task
            except asyncio.CancelledError:
                pass
            self._reconnect_task = None
        if self._connection is not None:
            await self._connection.close()
            self._connection = None
        if self._reader_task is not None:
            self._reader_task.cancel()
            try:
                await self._reader_task
            except asyncio.CancelledError:
                pass
            self._reader_task = None
        for future, _frame in self._pending.values():
            if not future.done():
                future.cancel()
        self._pending.clear()

    async def _open_connection(self) -> None:
        async with self._connect_lock:
            if self._connection is not None:
                return
            connection = await connect(
                self.url,
                additional_headers=self._headers(),
                max_size=1 << 20,
                open_timeout=15,
            )
            self._connection = connection
            self._reader_task = asyncio.create_task(self._reader(connection))
            self._connected.set()
            for _event_id, (_future, frame) in list(self._pending.items()):
                await connection.send(frame)

    def _schedule_reconnect(self) -> None:
        if self._closed:
            return
        if self._reconnect_task is None or self._reconnect_task.done():
            self._reconnect_task = asyncio.create_task(self._reconnect())

    async def _reconnect(self) -> None:
        delay = 0.25
        while not self._closed and self._connection is None:
            try:
                await self._open_connection()
                return
            except asyncio.CancelledError:
                raise
            except Exception:
                await asyncio.sleep(delay)
                delay = min(delay * 2, 5)

    async def _reader(self, connection: ClientConnection) -> None:
        try:
            async for raw in connection:
                message = json.loads(raw)
                kind = message.get("kind")
                client_event_id = message.get("clientEventId")
                if kind in {"ack", "error"} and client_event_id:
                    pending = self._pending.pop(client_event_id, None)
                    if pending is not None and not pending[0].done():
                        future = pending[0]
                        if kind == "error":
                            future.set_exception(RuntimeError(message.get("message", "event rejected")))
                        else:
                            future.set_result(message["event"])
                elif kind == "command":
                    raw_command = message["command"]
                    if raw_command["id"] in self._command_ids:
                        continue
                    self._command_ids.add(raw_command["id"])
                    await self._commands.put(
                        Command(
                            id=raw_command["id"],
                            type=raw_command["type"],
                            payload=raw_command.get("payload") or {},
                            actor=raw_command.get("actor") or {},
                        )
                    )
        except asyncio.CancelledError:
            raise
        except Exception:
            pass
        finally:
            if self._connection is connection:
                self._connection = None
                self._connected.clear()
                self._schedule_reconnect()

    async def _send(self, frame: str) -> None:
        while not self._closed:
            if self._connection is None:
                self._schedule_reconnect()
            await self._connected.wait()
            connection = self._connection
            if connection is None:
                continue
            try:
                await connection.send(frame)
                return
            except Exception:
                if self._connection is connection:
                    self._connection = None
                    self._connected.clear()
                    self._schedule_reconnect()
        raise RuntimeError("session is closed")

    async def emit(
        self,
        event_type: str,
        payload: dict[str, Any] | None = None,
        *,
        client_event_id: str | None = None,
        timeout: float = 30,
    ) -> dict[str, Any]:
        if self._closed:
            raise RuntimeError("session is closed")
        event_id = client_event_id or str(uuid.uuid4())
        loop = asyncio.get_running_loop()
        future: asyncio.Future[dict[str, Any]] = loop.create_future()
        frame = json.dumps(
            {
                "kind": "event",
                "clientEventId": event_id,
                "type": event_type,
                "payload": payload or {},
            },
            separators=(",", ":"),
        )
        self._pending[event_id] = (future, frame)
        await self._send(frame)
        try:
            return await asyncio.wait_for(future, timeout)
        finally:
            self._pending.pop(event_id, None)

    async def status(self, message: str, *, phase: str | None = None) -> dict[str, Any]:
        payload: dict[str, Any] = {"message": message}
        if phase:
            payload["phase"] = phase
        return await self.emit("agent.status.changed", payload)

    async def message(self, content: str, *, format: str = "markdown") -> dict[str, Any]:
        return await self.emit("agent.message.created", {"content": content, "format": format})

    async def _take_command(self, timeout: float | None = None) -> Command:
        if self._deferred_commands:
            return self._deferred_commands.popleft()
        if timeout is None:
            return await self._commands.get()
        return await asyncio.wait_for(self._commands.get(), timeout)

    async def _ack_command(self, command: Command) -> None:
        await self._send(
            json.dumps(
                {"kind": "command_ack", "commandId": command.id},
                separators=(",", ":"),
            )
        )

    async def next_command(self, timeout: float | None = None) -> Command:
        command = await self._take_command(timeout)
        await self._ack_command(command)
        return command

    def _restore_deferred(self, commands: list[Command]) -> None:
        self._deferred_commands.extendleft(reversed(commands))

    async def _wait_for_approval(
        self,
        approval_id: str,
        timeout: float | None = None,
    ) -> bool:
        deferred: list[Command] = []
        try:
            while True:
                command = await self._take_command(timeout)
                if (
                    command.type == "approval.result"
                    and command.payload.get("approvalId") == approval_id
                ):
                    await self._ack_command(command)
                    return command.payload.get("decision") == "approved"
                deferred.append(command)
        finally:
            self._restore_deferred(deferred)

    async def request_approval(
        self,
        message: str,
        *,
        tool_name: str = "",
        context: dict[str, Any] | None = None,
        timeout: float | None = None,
    ) -> bool:
        approval_id = str(uuid.uuid4())
        await self.emit(
            "approval.requested",
            {
                "approvalId": approval_id,
                "toolName": tool_name,
                "message": message,
                "context": context or {},
            },
        )
        return await self._wait_for_approval(approval_id, timeout)

    async def artifact(
        self,
        name: str,
        *,
        content_type: str,
        size: int,
        sha256: str,
        object_key: str,
    ) -> dict[str, Any]:
        return await self.emit(
            "artifact.created",
            {
                "name": name,
                "contentType": content_type,
                "size": size,
                "sha256": sha256,
                "objectKey": object_key,
            },
        )

    def _upload_url(self, resource: str) -> str:
        parsed = urlparse(self.url)
        scheme = "https" if parsed.scheme == "wss" else "http"
        base_path = parsed.path.removesuffix("/connect")
        return urlunparse((scheme, parsed.netloc, f"{base_path}/{resource}", "", "", ""))

    def _gateway_model_url(self, binding: str) -> str:
        if self.model_url:
            return f"{self.model_url.rstrip('/')}/{binding}/chat/completions"
        parsed = urlparse(self.url)
        scheme = "https" if parsed.scheme == "wss" else "http"
        base_path = parsed.path.removesuffix("/connect")
        return urlunparse(
            (scheme, parsed.netloc, f"{base_path}/models/{binding}/chat/completions", "", "", "")
        )

    def _model_completion_sync(self, binding: str, payload: dict[str, Any]) -> dict[str, Any]:
        request = Request(
            self._gateway_model_url(binding),
            data=json.dumps(payload, separators=(",", ":")).encode(),
            method="POST",
            headers=self._headers(
                **{"Content-Type": "application/json", "Accept": "application/json"}
            ),
        )
        with urlopen(request, timeout=600) as response:
            return json.loads(response.read())

    async def model_completion(
        self,
        binding: str,
        messages: list[dict[str, Any]],
        **parameters: Any,
    ) -> dict[str, Any]:
        """Call a Manifest-bound model without exposing its provider credential."""
        payload = {"messages": messages, **parameters}
        payload.pop("model", None)
        payload["stream"] = False
        return await asyncio.to_thread(self._model_completion_sync, binding, payload)

    def _mcp_url(self, server_ref: str, tool_name: str) -> str:
        parsed = urlparse(self.url)
        scheme = "https" if parsed.scheme == "wss" else "http"
        base_path = parsed.path.removesuffix("/connect")
        path = (
            f"{base_path}/mcp/{quote(server_ref, safe='')}"
            f"/tools/{quote(tool_name, safe='')}"
        )
        return urlunparse((scheme, parsed.netloc, path, "", "", ""))

    def _mcp_call_sync(
        self,
        server_ref: str,
        tool_name: str,
        arguments: dict[str, Any],
        approval_id: str | None,
    ) -> dict[str, Any]:
        payload: dict[str, Any] = {"arguments": arguments}
        if approval_id:
            payload["approvalId"] = approval_id
        request = Request(
            self._mcp_url(server_ref, tool_name),
            data=json.dumps(payload, separators=(",", ":")).encode(),
            method="POST",
            headers=self._headers(
                **{"Content-Type": "application/json", "Accept": "application/json"}
            ),
        )
        try:
            with urlopen(request, timeout=90) as response:
                return json.loads(response.read())
        except HTTPError as error:
            body = error.read()
            if error.code == 428:
                response = json.loads(body)
                return {"_approvalRequired": response["approvalId"]}
            raise RuntimeError(
                f"MCP tool call failed with status {error.code}: "
                f"{body.decode(errors='replace')}"
            ) from error

    async def mcp_tool_call(
        self,
        server_ref: str,
        tool_name: str,
        arguments: dict[str, Any] | None = None,
    ) -> dict[str, Any]:
        """Call a Manifest-allowed MCP tool, waiting for approval when required."""
        result = await asyncio.to_thread(
            self._mcp_call_sync,
            server_ref,
            tool_name,
            arguments or {},
            None,
        )
        approval_id = result.get("_approvalRequired")
        if not approval_id:
            return result
        if not await self._wait_for_approval(str(approval_id)):
            raise PermissionError("MCP tool call was rejected.")
        return await asyncio.to_thread(
            self._mcp_call_sync,
            server_ref,
            tool_name,
            arguments or {},
            str(approval_id),
        )

    def _upload_bytes(
        self,
        resource: str,
        content: bytes,
        headers: dict[str, str],
    ) -> dict[str, Any]:
        request = Request(
            self._upload_url(resource),
            data=content,
            method="POST",
            headers=self._headers(**headers),
        )
        with urlopen(request, timeout=120) as response:
            return json.loads(response.read())

    async def upload_artifact(
        self,
        path: str | Path,
        *,
        name: str | None = None,
        content_type: str = "application/octet-stream",
    ) -> dict[str, Any]:
        source = Path(path)
        content = await asyncio.to_thread(source.read_bytes)
        return await asyncio.to_thread(
            self._upload_bytes,
            "artifacts",
            content,
            {
                "Content-Type": content_type,
                "X-Artifact-Name": name or source.name,
            },
        )

    async def upload_checkpoint(
        self,
        path: str | Path,
        *,
        format: str = "application/octet-stream",
    ) -> dict[str, Any]:
        source = Path(path)
        content = await asyncio.to_thread(source.read_bytes)
        return await asyncio.to_thread(
            self._upload_bytes,
            "checkpoints",
            content,
            {
                "Content-Type": "application/octet-stream",
                "X-Checkpoint-Format": format,
            },
        )

    async def checkpoint(self, *, format: str, sha256: str, object_key: str) -> dict[str, Any]:
        return await self.emit(
            "checkpoint.created",
            {"format": format, "sha256": sha256, "objectKey": object_key},
        )

    async def complete(self, result: dict[str, Any] | None = None) -> dict[str, Any]:
        return await self.emit("session.completed", {"result": result or {}})

    async def fail(self, message: str) -> dict[str, Any]:
        return await self.emit("session.failed", {"message": message})
