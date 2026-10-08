"""Server-sent events that stream a growing log file until its task finishes."""

import asyncio
import json
from collections.abc import Callable
from pathlib import Path

from fastapi.responses import StreamingResponse


def stream_log(path: Path, is_finished: Callable[[], bool]) -> StreamingResponse:
    async def events():
        pos = 0
        idle_checks = 0
        while True:
            chunk = ""
            if path.is_file():
                with open(path, "rb") as f:
                    f.seek(pos)
                    data = f.read(256_000)
                    pos += len(data)
                    chunk = data.decode(errors="replace")
            if chunk:
                yield f"data: {json.dumps(chunk)}\n\n"
                continue
            finished = await asyncio.to_thread(is_finished)
            if finished:
                idle_checks += 1
                # one more read after the task finished to catch the last lines
                if idle_checks > 1:
                    yield "event: done\ndata: {}\n\n"
                    return
            await asyncio.sleep(1)

    return StreamingResponse(events(), media_type="text/event-stream",
                             headers={"Cache-Control": "no-cache", "X-Accel-Buffering": "no"})
