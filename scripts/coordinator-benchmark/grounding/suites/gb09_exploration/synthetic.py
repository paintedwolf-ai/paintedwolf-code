"""A local-only Fireworks fixture for the GB09 orchestration checkout."""
from __future__ import annotations

from io import BytesIO
import json
from threading import Lock

from .fireworks_transport import CHAT_PATH
from .spend import MODEL


FIXTURE_KEY = "gb09-synthetic-inference-only"


def _reply(content: bytes, content_type: str = "application/json", status: int = 200):
    response = BytesIO(content)
    response.status = status
    response.headers = {"Content-Type": content_type}
    return response


def _json(value) -> bytes:
    return json.dumps(value, separators=(",", ":")).encode()


class SyntheticFireworks:
    """Record mock sends without constructing an outbound HTTP client."""

    def __init__(self, *, tool: tuple[str, dict] | None = None, retry_once: bool = False) -> None:
        self.tool = tool
        self.sent: list[dict] = []
        self.lock = Lock()
        self.tool_sent = False
        self.retry_once = retry_once

    def __call__(self, key: str, path: str, body: bytes | None):
        if key != FIXTURE_KEY:
            raise ValueError("The synthetic provider received a non-fixture credential.")
        if body is None:
            return _reply(_json({
                "models": [{"name": MODEL, "kind": "HF_MODEL", "conversationConfig": {"chat": True}}],
                "data": [{"id": MODEL, "object": "model"}],
            }))
        if path != CHAT_PATH:
            return _reply(_json({"error": {"code": "invalid_fixture_path"}}), status=400)
        payload = json.loads(body)
        with self.lock:
            self.sent.append(payload)
            sent = len(self.sent)
            names = {entry.get("function", {}).get("name") for entry in payload.get("tools", ())}
            if self.retry_once and names and payload.get("stream"):
                self.retry_once = False
                return _reply(_json({"error": {"code": "fixture_retry"}}), status=503)
            tools = []
            if self.tool is not None and not self.tool_sent and self.tool[0] in names:
                name, args = self.tool
                tools = [{
                    "id": "call_d165_original", "type": "function",
                    "function": {"name": name, "arguments": json.dumps(args)},
                }]
                self.tool_sent = True
        reply_id = f"fixture-{sent}"
        usage = {"prompt_tokens": 96, "completion_tokens": 12, "total_tokens": 108}
        message = {"role": "assistant", "content": "Synthetic receipt acknowledged." if not tools else None}
        if tools:
            message["tool_calls"] = tools
        finish = "tool_calls" if tools else "stop"
        if not payload.get("stream"):
            return _reply(_json({
                "id": reply_id, "object": "chat.completion", "model": MODEL,
                "choices": [{"index": 0, "message": message, "finish_reason": finish}], "usage": usage,
            }))
        if tools:
            message["tool_calls"] = [{**call, "index": index} for index, call in enumerate(tools)]
        events = (
            {"choices": [{"index": 0, "delta": message, "finish_reason": None}]},
            {"choices": [{"index": 0, "delta": {}, "finish_reason": finish}]},
            {"choices": [], "usage": usage},
        )
        return _reply(b"".join(
            b"data: " + _json({"id": reply_id, "object": "chat.completion.chunk", "model": MODEL, **event}) + b"\n\n"
            for event in events
        ) + b"data: [DONE]\n\n", "text/event-stream")
