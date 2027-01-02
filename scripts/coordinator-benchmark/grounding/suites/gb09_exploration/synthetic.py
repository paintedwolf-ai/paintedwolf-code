"""A local-only Fireworks fixture for the GB09 orchestration checkout."""
from __future__ import annotations

from collections import deque
from io import BytesIO
import json
from threading import Lock

import plan_rows
import record_rows
from harness_requests import GroundedFinding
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

    def __init__(
        self, *, tool: tuple[str, dict] | None = None, retry_once: bool = False,
        coordinator_steps: tuple[tuple[str, dict], ...] = (),
        worker_steps: tuple[tuple[str, dict], ...] = (),
    ) -> None:
        self.coordinator_steps = deque((tool,) if tool is not None else coordinator_steps)
        self.worker_steps = deque(worker_steps)
        self.coordinator_calls: set[str] = set()
        self.sent: list[dict] = []
        self.status_codes: list[int] = []
        self.lock = Lock()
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
                self.status_codes.append(503)
                return _reply(_json({"error": {"code": "fixture_retry"}}), status=503)
            self.status_codes.append(200)
            tools = []
            # The worker starts after the coordinator's first step, so its chat holds none of the coordinator's calls.
            seen = {call.get("id") for message in payload.get("messages", ()) for call in message.get("tool_calls") or ()}
            coordinates = not self.coordinator_calls or bool(seen & self.coordinator_calls)
            steps = self.coordinator_steps if coordinates else self.worker_steps
            if steps and steps[0][0] in names:
                name, args = steps.popleft()
                call_id = f"call_d165_fixture_{sent}"
                if coordinates:
                    self.coordinator_calls.add(call_id)
                tools = [{
                    "id": call_id, "type": "function",
                    "function": {"name": name, "arguments": json.dumps(args)},
                }]
        reply_id = f"fixture-{sent}"
        usage = {"prompt_tokens": 96 + sent, "completion_tokens": 12, "total_tokens": 108 + sent}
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


def review_fixture() -> SyntheticFireworks:
    return SyntheticFireworks(
        coordinator_steps=(
            ("command", plan_rows.add("Review policy.go")),
            ("command", record_rows.start(record_rows.worker(
                "policy-review", "repo-researcher", goal="Review policy.go",
                done_when="The declared source is inspected.", mode="read", paths=["policy.go"],
            ))),
            ("command", record_rows.wait(record_rows.WORKER_CAME_BACK, 15)),
        ),
        worker_steps=(
            ("command", {"command": "cat -n policy.go"}),
            ("command", record_rows.deliver(
                "Inspect the shipping policy.", ["Review policy.go"],
                findings=[GroundedFinding(path="absent.go", line=90, evidence="read#999999", note="Unsupported fixture item.")],
            )),
            ("command", record_rows.deliver(
                "Inspected the shipping policy.", ["Review policy.go"],
                findings=[GroundedFinding(path="policy.go", line=6, evidence="read#1", note="Found the eligibility predicate.")],
            )),
        ),
    )
