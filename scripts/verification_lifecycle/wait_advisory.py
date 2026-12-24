"""Bounded structured early wait advisories emitted by supervised Go test binaries."""

import json
from pathlib import Path
import re
import time

QUIET_ENV = "PW_TEST_HEALTH_QUIET_SECONDS"
SAMPLE_ENV = "PW_TEST_HEALTH_SAMPLE_SECONDS"
PREFIX = "wait advisory: "
RECORD_TYPE = "wait_advisory"

UNSPECIFIED_STEP = "unspecified_wait"
UNKNOWN_TEST = "unknown_test"
UNKNOWN_STAGE = "unknown_stage"
UNKNOWN_PACKAGE = "unknown_package"

MAX_TEST_BYTES = 120
MAX_STEP_BYTES = 64
MAX_STAGE_BYTES = 64
MAX_PACKAGE_BYTES = 120
MAX_LINE_BYTES = 8192
MAX_ADVISORIES_PER_BINARY = 64
MAX_STAGE_ADVISORIES = 32
MAX_STATUS_ADVISORIES = 16

# Closed set of deliberate fixed producer wait phases; free-form wait text never enters advisories.
KNOWN_PHASES = frozenset({
    UNSPECIFIED_STEP,
    "session_idle_publication",
    "source_watch_recovery_after_resync",
})
_TEST_ID = re.compile(r"^[A-Za-z][A-Za-z0-9_]{0,119}$")
_STAGE_ID = re.compile(r"^[A-Za-z0-9_.:-]{1,64}$")
_PACKAGE_ID = re.compile(r"^[A-Za-z0-9._-]+(?:/[A-Za-z0-9._-]+)*$")


def advisory_path(events_path):
    """Sidecar JSONL path for a stage's wait advisories, separate from package outcomes."""
    path = Path(events_path)
    return path.with_name(path.name.removesuffix("-events.jsonl") + "-wait-advisories.jsonl")


def safe_test_id(value):
    """Return the static top-level Go test identifier, omitting any dynamic subtest suffix."""
    if not isinstance(value, str):
        return UNKNOWN_TEST
    base = value.split("/", 1)[0]
    return base if _TEST_ID.fullmatch(base) else UNKNOWN_TEST


def safe_step_id(value):
    """Return a deliberate fixed producer phase identifier, or UNSPECIFIED_STEP."""
    return value if isinstance(value, str) and value in KNOWN_PHASES else UNSPECIFIED_STEP


def safe_stage_id(value):
    if not isinstance(value, str):
        return UNKNOWN_STAGE
    return value if _STAGE_ID.fullmatch(value) else UNKNOWN_STAGE


def safe_package_id(value):
    if not isinstance(value, str) or len(value) > MAX_PACKAGE_BYTES:
        return UNKNOWN_PACKAGE
    return value if _PACKAGE_ID.fullmatch(value) else UNKNOWN_PACKAGE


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
    return {
        "type": RECORD_TYPE,
        "wait_id": wait_id,
        "test": safe_test_id(test),
        "step": safe_step_id(step),
    }


def build_record(parsed, *, stage, package, workers, observed_at=None):
    """Attach bounded stage, package, and worker context to a parsed wait advisory."""
    worker_count = workers if type(workers) is int and workers > 0 else 1
    return {
        "type": RECORD_TYPE,
        "stage": safe_stage_id(stage),
        "package": safe_package_id(package),
        "workers": worker_count,
        "wait_id": parsed["wait_id"],
        "test": safe_test_id(parsed["test"]),
        "step": safe_step_id(parsed["step"]),
        "observed_at": round(time.time() if observed_at is None else observed_at, 3),
    }


def format_progress_line(record):
    """One bounded progress line under the existing test execution framing prefix."""
    stage = safe_stage_id(record.get("stage", ""))
    package = safe_package_id(record.get("package", ""))
    test = safe_test_id(record.get("test", ""))
    step = safe_step_id(record.get("step", ""))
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
