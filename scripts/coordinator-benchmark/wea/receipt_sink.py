"""Single-pass allowlisted benchmark receipt serialization and synthetic canary screening."""

from __future__ import annotations

import base64
from dataclasses import dataclass
import fcntl
import json
import pathlib
import sys
from typing import Any, Iterable, Mapping
from urllib.parse import quote, quote_plus

CANARY_PREFIX = b"WEA_CANARY_"


def _json_escape(value: str, html_safe: bool) -> str:
    escaped = json.dumps(value, ensure_ascii=False)[1:-1]
    escaped = escaped.replace("\u2028", "\\u2028").replace("\u2029", "\\u2029")
    if html_safe:
        for char in ("<", ">", "&"):
            escaped = escaped.replace(char, f"\\u{ord(char):04x}")
    return escaped


def encoded_spellings(value: str) -> tuple[bytes, ...]:
    """Return distinct raw and encoded byte spellings for a sensitive or canary value."""
    if not value:
        return ()
    raw = value.encode("utf-8")
    spellings: dict[bytes, None] = {raw: None}
    for text in (
        quote_plus(value),
        quote(value, safe="$&+:=@"),
        _json_escape(value, False),
        _json_escape(value, True),
    ):
        spellings[text.encode("utf-8")] = None
        spellings[_json_escape(text, False).encode("utf-8")] = None
        spellings[_json_escape(text, True).encode("utf-8")] = None
    for encode in (base64.b64encode, base64.urlsafe_b64encode):
        encoded = encode(raw)
        spellings[encoded] = None
        spellings[encoded.rstrip(b"=")] = None
    return tuple(spellings)


def screen_bytes(raw: bytes, forbidden_values: Iterable[str] = ()) -> bool:
    """Return True iff serialized receipt bytes contain no canary marker or forbidden value."""
    if CANARY_PREFIX in raw:
        return False
    for value in forbidden_values:
        if not isinstance(value, str) or not value:
            continue
        for spelling in encoded_spellings(value):
            if spelling in raw:
                return False
    return True


@dataclass(frozen=True)
class CheckedReceipt:
    payload: dict[str, Any]
    raw_bytes: bytes
    screened_clean: bool


def serialize_and_screen(
    payload: Mapping[str, Any],
    *,
    failure_receipt: Mapping[str, Any],
    allowlist: Iterable[str] | None = None,
    forbidden_values: Iterable[str] = (),
    indent: int | None = 2,
) -> CheckedReceipt:
    """Serialize an allowlisted public receipt once and screen those exact UTF-8 bytes."""
    if allowlist is not None:
        allowed = tuple(allowlist)
        projected = {key: payload[key] for key in allowed if key in payload}
    else:
        projected = dict(payload)

    forbidden = tuple(v for v in forbidden_values if isinstance(v, str) and v)
    raw_bytes = (json.dumps(projected, indent=indent, sort_keys=True) + "\n").encode("utf-8")
    if screen_bytes(raw_bytes, forbidden):
        return CheckedReceipt(payload=projected, raw_bytes=raw_bytes, screened_clean=True)

    fallback = dict(failure_receipt)
    fail_bytes = (json.dumps(fallback, indent=indent, sort_keys=True) + "\n").encode("utf-8")
    if not screen_bytes(fail_bytes, forbidden):
        raise ValueError("minimal failure receipt failed canary screen")
    return CheckedReceipt(payload=fallback, raw_bytes=fail_bytes, screened_clean=False)


def write_checked_receipt(path: pathlib.Path, checked: CheckedReceipt, *, exclusive: bool = False) -> None:
    """Persist only already-screened receipt bytes to disk."""
    mode = "xb" if exclusive else "wb"
    with path.open(mode) as handle:
        handle.write(checked.raw_bytes)


def append_checked_ledger(path: pathlib.Path, checked: CheckedReceipt) -> None:
    """Append a single-line already-screened JSONL receipt under an exclusive file lock."""
    if not checked.raw_bytes.endswith(b"\n") or b"\n" in checked.raw_bytes[:-1]:
        raise ValueError("JSONL ledger receipts must be a single newline-terminated JSON line")
    with path.open("ab") as ledger:
        fcntl.flock(ledger.fileno(), fcntl.LOCK_EX)
        ledger.write(checked.raw_bytes)


def emit_checked_stdout(checked: CheckedReceipt) -> None:
    """Emit only already-screened receipt bytes to stdout."""
    sys.stdout.write(checked.raw_bytes.decode("utf-8"))
    sys.stdout.flush()
