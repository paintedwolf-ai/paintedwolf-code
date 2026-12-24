"""Bounded, sanitized early wait advisories emitted by supervised Go test binaries."""

import json
from pathlib import Path
import re
import time

QUIET_ENV = "PW_TEST_HEALTH_QUIET_SECONDS"
SAMPLE_ENV = "PW_TEST_HEALTH_SAMPLE_SECONDS"
PREFIX = "wait advisory: "
RECORD_TYPE = "wait_advisory"

MAX_FIELD_BYTES = 120
MAX_STAGE_BYTES = 64
MAX_LINE_BYTES = 8192
MAX_ADVISORIES_PER_BINARY = 64
MAX_STAGE_ADVISORIES = 32
MAX_STATUS_ADVISORIES = 16

_ANSI_ESCAPE = re.compile(r"\x1b\[[0-9;?]*[ -/]*[@-~]")
_CONTROL = re.compile(r"[\x00-\x1f\x7f]+")
_SPACES = re.compile(r"\s+")
_URL = re.compile(r"https?://\S+")
_AUTH_SCHEME = re.compile(r"\b(?:bearer|basic|token)\s+[A-Za-z0-9._~+/=-]{4,}", re.IGNORECASE)
_KV_SECRET = re.compile(
    r"\b(?:token|secret|password|passwd|pwd|api[_-]?key|access[_-]?key|"
    r"auth(?:orization)?|credential|cookie|session[_-]?key)\s*[:=]\s*\S+",
    re.IGNORECASE,
)
_KNOWN_TOKEN = re.compile(r"\b(?:gh[pousr]_[A-Za-z0-9_]+|sk-[A-Za-z0-9_-]+|AKIA[0-9A-Z]{16})\b")
_UNIX_PATH = re.compile(r"(^|[\s=:(\[\"'])(/(?:[^\s/\"'`\),;]+/)*[^\s/\"'`\),;]+)")
_WIN_PATH = re.compile(r"\b[A-Za-z]:\\[^\s\"'`\),;]+")


def advisory_path(events_path):
    """Sidecar JSONL path for a stage's wait advisories, separate from package outcomes."""
    path = Path(events_path)
    return path.with_name(path.name.removesuffix("-events.jsonl") + "-wait-advisories.jsonl")


def clamp_utf8(text, limit):
    encoded = text.encode("utf-8", "replace")
    if limit <= 0 or len(encoded) <= limit:
        return text
    if limit <= 3:
        return encoded[:limit].decode("utf-8", "ignore")
    return encoded[: limit - 3].decode("utf-8", "ignore") + "..."


def sanitize_field(value, limit=MAX_FIELD_BYTES):
    """Strip control bytes and redact paths, URLs, and credential-like values."""
    text = str(value)
    text = _ANSI_ESCAPE.sub("", text)
    text = _CONTROL.sub(" ", text)
    text = _URL.sub("[redacted]", text)
    text = _AUTH_SCHEME.sub("[redacted]", text)
    text = _KV_SECRET.sub("[redacted]", text)
    text = _KNOWN_TOKEN.sub("[redacted]", text)
    text = _UNIX_PATH.sub(r"\1[redacted]", text)
    text = _WIN_PATH.sub("[redacted]", text)
    text = _SPACES.sub(" ", text).strip()
    return clamp_utf8(text, limit)


def parse_line(raw_line):
    """Parse one advisory line from a test binary's combined output, or return None."""
    if isinstance(raw_line, bytes):
        text = raw_line.decode("utf-8", "replace")
    else:
        text = str(raw_line)
    text = text.replace("\x16", "").strip()
    if not text.startswith(PREFIX):
        return None
    try:
        payload = json.loads(text[len(PREFIX):])
    except ValueError:
        return None
    if not isinstance(payload, dict) or payload.get("type") != RECORD_TYPE:
        return None
    wait_id = payload.get("id")
    test = payload.get("test")
    step = payload.get("step")
    if type(wait_id) is not int or wait_id < 0 or not isinstance(test, str) or not isinstance(step, str):
        return None
    clean_test = sanitize_field(test, MAX_FIELD_BYTES)
    clean_step = sanitize_field(step, MAX_FIELD_BYTES)
    if not clean_test or not clean_step:
        return None
    return {"type": RECORD_TYPE, "wait_id": wait_id, "test": clean_test, "step": clean_step}


def build_record(parsed, *, stage, package, workers, observed_at=None):
    """Attach bounded stage, package, and worker context to a parsed wait advisory."""
    worker_count = workers if type(workers) is int and workers > 0 else 1
    return {
        "type": RECORD_TYPE,
        "stage": sanitize_field(stage, MAX_STAGE_BYTES),
        "package": sanitize_field(package, MAX_FIELD_BYTES),
        "workers": worker_count,
        "wait_id": parsed["wait_id"],
        "test": sanitize_field(parsed["test"], MAX_FIELD_BYTES),
        "step": sanitize_field(parsed["step"], MAX_FIELD_BYTES),
        "observed_at": round(time.time() if observed_at is None else observed_at, 3),
    }


def format_progress_line(record):
    """One bounded progress line under the existing test execution framing prefix."""
    stage = sanitize_field(record.get("stage", ""), MAX_STAGE_BYTES) or "stage"
    package = sanitize_field(record.get("package", ""), MAX_FIELD_BYTES)
    test = sanitize_field(record.get("test", ""), MAX_FIELD_BYTES)
    step = sanitize_field(record.get("step", ""), MAX_FIELD_BYTES)
    workers = record.get("workers", 1)
    return f"test execution: {stage}: wait advisory: {package} {test}: {step} (workers {workers})"


class StreamScanner:
    """Incrementally extracts advisory records from chunked combined binary output."""

    def __init__(self, *, max_line_bytes=MAX_LINE_BYTES, max_records=MAX_ADVISORIES_PER_BINARY):
        self.max_line_bytes = max_line_bytes
        self.max_records = max_records
        self._buffer = bytearray()
        self._dropping = False
        self._emitted = 0

    def feed(self, chunk):
        if not chunk or self._emitted >= self.max_records:
            return []
        found = []
        start = 0
        while start < len(chunk) and self._emitted < self.max_records:
            newline = chunk.find(b"\n", start)
            if newline == -1:
                piece = chunk[start:]
                if not self._dropping:
                    if len(self._buffer) + len(piece) > self.max_line_bytes:
                        self._buffer.clear()
                        self._dropping = True
                    else:
                        self._buffer.extend(piece)
                break
            piece = chunk[start:newline]
            start = newline + 1
            if self._dropping:
                self._dropping = False
                continue
            if len(self._buffer) + len(piece) > self.max_line_bytes:
                self._buffer.clear()
                continue
            self._buffer.extend(piece)
            record = parse_line(bytes(self._buffer))
            self._buffer.clear()
            if record is not None:
                self._emitted += 1
                found.append(record)
        return found

    def finish(self):
        if self._dropping or not self._buffer or self._emitted >= self.max_records:
            self._buffer.clear()
            self._dropping = False
            return []
        record = parse_line(bytes(self._buffer))
        self._buffer.clear()
        if record is None:
            return []
        self._emitted += 1
        return [record]
