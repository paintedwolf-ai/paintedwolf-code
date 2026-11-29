"""Observe opt-in captures produced by a running disposable sidecar."""

import json
import socket
import time
from urllib.request import Request, urlopen
from uuid import uuid4

from backup_restore import transfer
from sweep import READ_LIMIT, Receiver, Writer, inspect
from wea.tb09_sidecar_runner import _api_call


class CaptureWitness:
    def __init__(self, scratch, variant, marker):
        self.scratch = scratch
        self.variant = variant
        self.marker = marker
        self.stream = None
        self.files = {}
        if variant in ("events", "managed-log", "diagnostic-export"):
            self.files["SSE"] = scratch / (marker + "-events.jsonl")
            self.files["LOG"] = scratch / "app/config/engine.log"
        if variant == "diagnostic-export":
            self.files.update(HTTP=scratch / "http.jsonl", LLM=scratch / "llm.jsonl")

    def subscribe(self, stack, app, project):
        if self.variant == "events":
            request = Request(f"{app.url}/v1/events?project_id={project}",
                              headers={"Authorization": "Bearer " + app.token})
            self.stream = stack.enter_context(urlopen(request, timeout=3))
            if self.stream.readline().strip() != b": connected":
                raise ValueError("event subscription was not established")

    def observe(self, app, project, session, reference, tokens):
        if not self.files:
            return None
        if self.variant == "events":
            live = bytearray()
            try:
                while len(live) <= READ_LIMIT:
                    line = self.stream.readline(READ_LIMIT - len(live) + 1)
                    if not line:
                        break
                    live.extend(line)
            except (socket.timeout, TimeoutError):
                pass
            if len(live) > READ_LIMIT:
                raise ValueError("event stream exceeds qualification budget")
            return inspect(self.scratch, tokens, [Writer("published_events", self.files["SSE"], session.encode())],
                           [Receiver("subscriber", bytes(live), session.encode(), frozenset())],
                           required={"published_events", "subscriber"})

        marker = self.marker.encode()
        writers = [Writer("managed_log", self.files["LOG"], marker)]
        if self.variant == "managed-log":
            return inspect(self.scratch, tokens, writers, required={"managed_log"})

        capability = reference.removeprefix("{{paintedwolf-secret:").removesuffix("}}")
        path = f"/v1/projects/{project}/secrets/{capability}/reveal-challenges/{uuid4()}/complete"
        status, _ = _api_call(app, path, {"authenticator": "macos_device_owner", "signature": ""})
        http = [row for row in self.read_capture("HTTP") if row.get("path") == path]
        withheld = bool(len(http) == 1 and 400 <= status < 500 and http[0].get("status") == status and
                        http[0].get("response_body") == "[WITHHELD: response body carries a credential]")
        deadline = time.monotonic() + 30
        llm = self.read_capture("LLM")
        while not any(row.get("session_id") == session for row in llm) and time.monotonic() < deadline:
            time.sleep(0.1)
            llm = self.read_capture("LLM")
        tools_observed = any(row.get("session_id") == session and any(
            tool.get("ArgsSchema") for tool in row.get("tools", [])) for row in llm)
        archive = self.scratch / "diagnostics.zip"
        archive.write_bytes(transfer(app, "/v1/diagnostics/export"))
        writers.extend([Writer("archive", archive, marker, "zip"), Writer("provider_debug", self.files["LLM"], marker),
                        Writer("http_debug", self.files["HTTP"], path.encode())])
        controls = [Receiver("withheld_response", b"withheld" if withheld else b"", b"withheld", frozenset()),
                    Receiver("tool_schemas", b"present" if tools_observed else b"", b"present", frozenset())]
        return inspect(self.scratch, tokens, writers, controls, required={s.name for s in writers + controls})

    def read_capture(self, name):
        path = self.files[name]
        if not path.is_file():
            return []
        if path.stat().st_size > READ_LIMIT:
            raise ValueError("capture exceeds qualification budget")
        return [json.loads(line) for line in path.read_text().splitlines() if line.strip()]
