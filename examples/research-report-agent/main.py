import asyncio
import json
import uuid
from pathlib import Path
from typing import Any
from urllib.request import urlopen

from agent_platform import Session


SYSTEM_PROMPT = """You are a research assistant running in a collaborative Agent platform.
Give concise, evidence-conscious answers. The user may steer you while the session is
running. Do not claim to have browsed or used sources that were not provided."""


def response_text(response: dict[str, Any]) -> str:
    try:
        content = response["choices"][0]["message"]["content"]
    except (KeyError, IndexError, TypeError):
        return "The model returned a response in an unsupported format."
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "\n".join(
            str(part.get("text", ""))
            for part in content
            if isinstance(part, dict) and part.get("text")
        )
    return str(content)


async def ask_model(
    session: Session,
    history: list[dict[str, Any]],
    fallback: str,
) -> str:
    try:
        response = await session.model_completion(
            "primary",
            history,
            temperature=0.2,
        )
        return response_text(response)
    except Exception as error:
        await session.status(
            f"Model Gateway unavailable; using the local fallback ({type(error).__name__}).",
            phase="fallback",
        )
        return fallback


async def main() -> None:
    async with Session.from_environment() as session:
        topic = str(session.input.get("topic", "collaborative agents"))
        checkpoint_test = session.input.get("checkpointTest")
        if isinstance(checkpoint_test, dict):
            restored = session.restored_checkpoint()
            if restored is not None:
                # Report the size rather than megabytes of padding.
                head = restored.decode(errors="replace").split("\n", 1)[0]
                await session.message(
                    f"Restored checkpoint: {head} ({len(restored)} bytes)"
                )
                await session.complete(
                    {"checkpointRestored": True, "checkpointId": session.checkpoint_id}
                )
                return
            content = str(checkpoint_test.get("content", "checkpoint state"))
            # Padding lets a test request a checkpoint larger than a Kubernetes
            # Secret can carry, which is what the fetch path has to handle.
            padding = int(checkpoint_test.get("sizeBytes", 0))
            if padding > len(content):
                content += "\n" + "x" * (padding - len(content) - 1)
            checkpoint_path = Path("/workspace/validation.checkpoint")
            checkpoint_path.write_text(content, encoding="utf-8")
            checkpoint = await session.upload_checkpoint(
                checkpoint_path,
                format="text/plain",
            )
            await session.message(f"Created checkpoint {checkpoint['id']}.")
            await session.complete(
                {"checkpointCreated": True, "checkpointId": checkpoint["id"]}
            )
            return
        egress_test = session.input.get("egressTest")
        if isinstance(egress_test, dict):
            target = str(egress_test["url"])
            try:
                with await asyncio.to_thread(urlopen, target, None, 20) as response:
                    content = response.read().decode(errors="replace")
                await session.message("Egress response: " + content)
                await session.complete({"egressAllowed": True})
            except Exception as error:
                await session.message(f"Egress blocked: {type(error).__name__}")
                await session.complete({"egressAllowed": False})
            return
        mcp_test = session.input.get("mcp")
        if isinstance(mcp_test, dict):
            await session.status("Calling the configured MCP tool", phase="tool")
            result = await session.mcp_tool_call(
                str(mcp_test["serverRef"]),
                str(mcp_test["toolName"]),
                dict(mcp_test.get("arguments") or {}),
            )
            await session.message(
                "MCP result:\n\n```json\n"
                + json.dumps(result, indent=2, sort_keys=True)
                + "\n```"
            )
            await session.complete({"mcp": True, "tool": mcp_test["toolName"]})
            return
        history: list[dict[str, Any]] = [
            {"role": "system", "content": SYSTEM_PROMPT},
            {
                "role": "user",
                "content": (
                    f"Prepare a compact research brief about: {topic}. "
                    "Explain the key idea and recommend a practical next step."
                ),
            },
        ]
        fallback = (
            f"## {topic}\n\n"
            "Collaborative Agent runtimes separate model decisions from execution, "
            "governance, observability, and human control.\n\n"
            "A practical next step is to validate one bounded workflow with explicit "
            "tool permissions, replayable events, and human approval."
        )

        await session.status("Asking the selected model", phase="research")
        answer = await ask_model(session, history, fallback)
        history.append({"role": "assistant", "content": answer})
        await session.message(answer)

        report = f"# Research brief: {topic}\n\n{answer}\n"
        approval_id = str(uuid.uuid4())
        await session.status("Waiting for publication approval", phase="approval")
        await session.emit(
            "approval.requested",
            {
                "approvalId": approval_id,
                "toolName": "publish_report",
                "message": "Publish the generated research brief?",
                "context": {"topic": topic},
            },
        )

        approved: bool | None = None
        while approved is None:
            command = await session.next_command()
            if command.type == "approval.result" and command.payload.get("approvalId") == approval_id:
                approved = command.payload.get("decision") == "approved"
                continue
            if command.type == "instruction":
                instruction = str(command.payload.get("content", "")).strip()
                if not instruction:
                    continue
                history.append({"role": "user", "content": instruction})
                await session.status("Responding to human guidance", phase="conversation")
                reply = await ask_model(
                    session,
                    history,
                    "I received the instruction, but the configured model is unavailable.",
                )
                history.append({"role": "assistant", "content": reply})
                await session.message(reply)
                report += f"\n\n## Follow-up\n\n{reply}\n"

        if not approved:
            await session.message("Publishing was rejected. The session will finish without an artifact.")
            await session.complete({"published": False})
            return

        output = Path("/workspace/research-brief.md")
        output.write_text(report, encoding="utf-8")
        await session.upload_artifact(output, content_type="text/markdown")
        await session.message("The report was approved and created as an artifact.")
        await session.complete({"published": True, "artifact": output.name})


if __name__ == "__main__":
    asyncio.run(main())
