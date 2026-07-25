# Multiplayer Agent Python SDK

The SDK connects an agent process to a platform session. The runtime worker
injects `AGENT_PLATFORM_AGENT_URL`, `AGENT_PLATFORM_AGENT_TOKEN`,
`AGENT_PLATFORM_SESSION_ID`, and `AGENT_PLATFORM_SESSION_INPUT`.

```python
import asyncio
from agent_platform import Session

async def main():
    async with Session.from_environment() as session:
        await session.status("Working")
        await session.message("The agent is connected.")
        await session.complete({"ok": True})

asyncio.run(main())
```

