"""Small stateless application with a task-owned lifespan and an open SSE stream."""
import asyncio
from contextlib import asynccontextmanager


@asynccontextmanager
async def lifespan():
    owner = asyncio.current_task()
    try:
        yield {"Authorization": "Bearer fixture"}
    finally:
        if asyncio.current_task() is not owner:
            raise RuntimeError("lifespan exited in a different task")


async def stream(receive, send):
    await send({"type": "http.response.start", "status": 200,
                "headers": [(b"content-type", b"text/event-stream")]})
    await send({"type": "http.response.body", "body": b"data: connected\n\n", "more_body": True})
    while (await receive())["type"] != "http.disconnect":
        pass
