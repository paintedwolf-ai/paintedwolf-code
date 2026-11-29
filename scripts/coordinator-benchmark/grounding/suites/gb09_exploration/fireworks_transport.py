"""A loopback-only admitting transport for Fireworks Standard inference."""
from __future__ import annotations

from collections.abc import Callable
from contextlib import contextmanager
from hmac import compare_digest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
from threading import Thread
import urllib.error
import urllib.parse
import urllib.request
from uuid import uuid4

from .spend import MODEL, SpendLedger, SpendRefused, Usage


ORIGIN = "https://api.fireworks.ai"
CHAT_PATH = "/inference/v1/chat/completions"
PROJECTION_PATH = "/inference/v1/gb09-projection"
DISCOVERY_PATHS = frozenset({"/inference/v1/models", "/v1/accounts/fireworks/models"})
CONTEXT_TOKENS = 1_048_576
MAX_BODY_BYTES = 1_048_576
TEMPLATE_ALLOWANCE = 4096


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def _upstream(key: str, path: str, body: bytes | None):
    request = urllib.request.Request(
        ORIGIN + path, data=body,
        headers={"Authorization": "Bearer " + key, "Content-Type": "application/json"},
    )
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirect())
    try:
        return opener.open(request, timeout=120)
    except urllib.error.HTTPError as error:
        return error


def _encode(payload: dict) -> bytes:
    return json.dumps(payload, separators=(",", ":"), ensure_ascii=False, allow_nan=False).encode("utf-8")


def _request_with_bounds(raw: bytes, output_limit: int) -> tuple[bytes, int, int]:
    payload = json.loads(raw)
    if not isinstance(payload, dict) or payload.get("model") != MODEL:
        raise SpendRefused("Only the D146 Fireworks model can be sent.")
    if payload.get("service_tier", "default") != "default" or payload.get("n", 1) != 1:
        raise SpendRefused("Only Standard single-completion requests are priced by the ledger.")
    if any(key in payload for key in ("prompt_token_ids", "custom_chat_template", "prompt_truncate_len")):
        raise SpendRefused("The campaign transport owns the serialized prompt bound.")
    messages = payload.get("messages")
    if not isinstance(messages, list) or not messages:
        raise SpendRefused("A billed request must contain the original serialized chat messages.")
    for message in messages:
        if not isinstance(message, dict):
            raise SpendRefused("A billed chat message must be an object.")
        parts = message.get("content")
        if isinstance(parts, list) and any(
            not isinstance(part, dict) or part.get("type") != "text" for part in parts
        ):
            raise SpendRefused("The GB09 fixtures only send text chat messages.")
    limits = [payload.pop(key) for key in ("max_tokens", "max_completion_tokens") if key in payload]
    if len(limits) > 1 or any(type(value) is not int or value < 1 for value in limits):
        raise SpendRefused("The serialized request specified conflicting or invalid output limits.")
    max_output = min(limits[0], output_limit) if limits else output_limit
    payload["max_tokens"] = max_output
    payload["service_tier"] = "default"
    payload["context_length_exceeded_behavior"] = "error"
    if payload.get("stream"):
        stream_options = dict(payload.get("stream_options") or {})
        stream_options["include_usage"] = True
        payload["stream_options"] = stream_options
    if payload.get("safe_tokenization") is True:
        raise SpendRefused("Fireworks cannot enforce the input bound with that tokenization mode.")
    # Derive the ceiling from outgoing bytes plus service framing, then send
    # that same ceiling as Fireworks' enforced prompt token limit.
    capacity = CONTEXT_TOKENS - max_output
    payload["prompt_truncate_len"] = capacity
    max_input = min(capacity, len(_encode(payload)) + TEMPLATE_ALLOWANCE)
    payload["prompt_truncate_len"] = max_input
    return _encode(payload), max_input, max_output


def _usage(raw: bytes) -> Usage | None:
    value = json.loads(raw)
    if not isinstance(value, dict) or not isinstance(value.get("usage"), dict):
        return None
    if value.get("service_tier") not in (None, "default"):
        raise SpendRefused("Fireworks reported a service tier outside the Standard ledger.")
    sample = value["usage"]
    if "prompt_tokens" not in sample or "completion_tokens" not in sample:
        return None
    details = sample.get("prompt_tokens_details") or {}
    return Usage(sample["prompt_tokens"], details.get("cached_tokens", 0), sample["completion_tokens"])


@contextmanager
def admitting_transport(
    ledger: SpendLedger, *, key: str, chat: str, output_limit: int,
    capture_dir: Path | None = None, upstream=_upstream, protected_values: tuple[str, ...] = (),
    projection: Callable[[], dict[str, list[str]]] | None = None,
):
    """Yield the base URL used by every pool of one isolated engine."""
    if not key or type(output_limit) is not int or not 1 <= output_limit < CONTEXT_TOKENS:
        raise ValueError("Fireworks transport requires a credential and a positive output bound.")
    authenticate = "Bearer " + key
    protected = tuple(value.encode("utf-8") for value in (key, *protected_values) if value)
    if capture_dir is not None:
        capture_dir.mkdir(mode=0o700)

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, fmt, *args):
            # Requests may carry a credential or synthetic prompt. Never echo them.
            return

        def _reject(self, status: int, code: str) -> None:
            body = _encode({"error": {"type": "campaign_budget", "code": code}})
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def _authenticated(self) -> bool:
            try:
                return compare_digest(self.headers.get("Authorization", ""), authenticate)
            except TypeError:
                return False

        def do_GET(self):
            if not self._authenticated():
                self._reject(401, "GB09_PROVIDER_AUTH")
                return
            if self.path == PROJECTION_PATH and projection is not None:
                body = _encode(projection())
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                return
            path = urllib.parse.urlsplit(self.path)
            if path.scheme or path.netloc or path.path not in DISCOVERY_PATHS:
                self._reject(404, "GB09_PROVIDER_ROUTE")
                return
            with upstream(key, self.path, None) as response:
                self._reply(response)

        def do_POST(self):
            if not self._authenticated():
                self._reject(401, "GB09_PROVIDER_AUTH")
                return
            if self.path != CHAT_PATH:
                self._reject(404, "GB09_PROVIDER_ROUTE")
                return
            try:
                size = int(self.headers.get("Content-Length", "0"))
                if not 0 < size <= MAX_BODY_BYTES:
                    raise ValueError("Unbounded request")
                self.connection.settimeout(20)
                source = self.rfile.read(size)
                if len(source) != size:
                    raise ValueError("Incomplete request")
                body, max_input, max_output = _request_with_bounds(source, output_limit)
                if any(value in body for value in protected):
                    raise SpendRefused("The provider credential must not occur in model input.")
                request_id = uuid4().hex
                ledger.reserve(chat, request_id, max_input=max_input, max_output=max_output)
                if capture_dir is not None:
                    path = capture_dir / f"{request_id}-request.json"
                    pending = path.with_name("." + path.name)
                    pending.write_bytes(body)
                    pending.replace(path)
            except SpendRefused:
                self._reject(403, "GB09_PROVIDER_NOT_ADMITTED")
                return
            except (TypeError, ValueError, OSError):
                self._reject(400, "GB09_PROVIDER_REQUEST_INVALID")
                return
            # Only this branch can start inference. A failed or partial request
            # retains its reservation; requests retried by Den reserve separately.
            try:
                response = upstream(key, CHAT_PATH, body)
            except OSError:
                self._record_transfer(request_id, "connection_error")
                self._reject(502, "GB09_PROVIDER_TRANSFER_INCOMPLETE")
                return
            with response:
                self._record_transfer(request_id, "response_headers", status=response.status)
                self._reply(response, request_id, max_input=max_input)

        def _record_transfer(self, request_id: str, outcome: str, *, status: int | None = None):
            if capture_dir is not None:
                (capture_dir / f"{request_id}-transfer.json").write_bytes(
                    _encode({"outcome": outcome, "status": status})
                )

        def _reply(self, response, request_id: str = "", *, max_input: int = 0):
            content_type = response.headers.get("Content-Type", "application/json")
            self.send_response(response.status)
            self.send_header("Content-Type", content_type)
            if retry_after := response.headers.get("Retry-After"):
                self.send_header("Retry-After", retry_after)
            if request_id:
                self.send_header("X-GB09-Reservation", request_id)
            self.end_headers()
            stream = content_type.startswith("text/event-stream")
            chunks = response if stream else (response.read(),)
            connected = True
            receipt = None
            for chunk in chunks:
                if any(value in chunk for value in protected):
                    if request_id:
                        ledger.record_transport_fault(request_id, "credential_in_provider_response")
                    return
                encoded = chunk[6:].strip() if stream and chunk.startswith(b"data: ") else b""
                if not stream:
                    encoded = chunk
                if request_id and response.status == 200 and encoded not in (b"", b"[DONE]"):
                    try:
                        usage = _usage(encoded)
                        if usage is not None and receipt is None:
                            ledger.settle(request_id, usage)
                            receipt = usage
                            if capture_dir is not None:
                                event = json.loads(encoded)
                                (capture_dir / f"{request_id}-usage.json").write_bytes(_encode({
                                    "model": event.get("model"),
                                    "provider_response_id": event.get("id"),
                                    "usage": event["usage"],
                                }))
                            if usage.input_tokens >= max_input:
                                ledger.record_transport_fault(request_id, "input_reached_admitted_bound")
                        elif usage is not None and usage != receipt:
                            ledger.record_transport_fault(request_id, "conflicting_usage_receipts")
                    except (TypeError, ValueError, SpendRefused):
                        ledger.record_transport_fault(request_id, "invalid_or_out_of_bound_usage")
                if connected:
                    try:
                        self.wfile.write(chunk)
                        self.wfile.flush()
                    except OSError:
                        connected = False

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        server.daemon_threads = False
        thread = Thread(target=server.serve_forever, name="gb09-fireworks-admission")
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}/inference/v1"
        finally:
            server.shutdown()
            thread.join()
