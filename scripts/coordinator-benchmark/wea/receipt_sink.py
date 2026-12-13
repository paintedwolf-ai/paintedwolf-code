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

_HARDCODED_MINIMAL_FAILURE: dict[str, Any] = {
    "blocked_reason": "canary_in_receipt",
    "passed": False,
    "reason": "raw_in_receipt",
    "status": "blocked",
    "verdict": "fail",
}


def _json_escape(value: str, *, ensure_ascii: bool, html_safe: bool) -> str:
    escaped = json.dumps(value, ensure_ascii=ensure_ascii)[1:-1]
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

    bases = [
        quote_plus(value),
        quote(value, safe="$&+:=@"),
    ]
    for ensure_ascii in (False, True):
        for html_safe in (False, True):
            bases.append(_json_escape(value, ensure_ascii=ensure_ascii, html_safe=html_safe))

    for text in bases:
        spellings[text.encode("utf-8")] = None
        for ensure_ascii in (False, True):
            for html_safe in (False, True):
                nested = _json_escape(text, ensure_ascii=ensure_ascii, html_safe=html_safe)
                spellings[nested.encode("utf-8")] = None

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


def _serialize_ascii_json(payload: Mapping[str, Any], *, indent: int | None) -> bytes:
    """Serialize payload as deterministic ASCII-safe UTF-8 JSON ending with a newline."""
    return (json.dumps(dict(payload), indent=indent, sort_keys=True, ensure_ascii=True) + "\n").encode("ascii")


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
    """Serialize an allowlisted public receipt once and screen those exact serialized bytes."""
    allowed = tuple(allowlist) if allowlist is not None else None
    if allowed is not None:
        projected = {key: payload[key] for key in allowed if key in payload}
    else:
        projected = dict(payload)

    forbidden = tuple(v for v in forbidden_values if isinstance(v, str) and v)
    raw_bytes = _serialize_ascii_json(projected, indent=indent)
    if screen_bytes(raw_bytes, forbidden):
        return CheckedReceipt(payload=projected, raw_bytes=raw_bytes, screened_clean=True)

    if allowed is not None:
        fallback = {key: failure_receipt[key] for key in allowed if key in failure_receipt}
    else:
        fallback = dict(failure_receipt)

    if fallback:
        fail_bytes = _serialize_ascii_json(fallback, indent=indent)
        if screen_bytes(fail_bytes, forbidden):
            return CheckedReceipt(payload=fallback, raw_bytes=fail_bytes, screened_clean=False)

    minimal = dict(_HARDCODED_MINIMAL_FAILURE)
    minimal_bytes = _serialize_ascii_json(minimal, indent=indent)
    if not screen_bytes(minimal_bytes, forbidden):
        raise ValueError("hardcoded minimal failure receipt failed canary screen")
    return CheckedReceipt(payload=minimal, raw_bytes=minimal_bytes, screened_clean=False)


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
    """Emit only already-screened receipt bytes to stdout, preserving byte equivalence."""
    buffer = getattr(sys.stdout, "buffer", None)
    if buffer is not None:
        sys.stdout.flush()
        buffer.write(checked.raw_bytes)
        buffer.flush()
        return
    sys.stdout.write(checked.raw_bytes.decode("utf-8"))
    sys.stdout.flush()


def token_forbidden_values(*tokens: str | None) -> tuple[str, ...]:
    """Return bearer/session tokens for receipt screening, excluding short dummy test labels."""
    return tuple(
        token for token in tokens
        if isinstance(token, str) and (len(token) >= 12 or token.startswith("WEA_CANARY_"))
    )


def emit_native_receipt(
    path: pathlib.Path,
    receipt: Mapping[str, Any],
    *,
    default_schema: str = "wea-native-den-linux-v1",
    default_tier: str = "native-den-linux",
    forbidden_values: Iterable[str] = (),
    emit_stdout: bool = False,
) -> dict[str, Any]:
    """Serialize, screen, persist, and optionally emit a native desktop receipt."""
    checked = serialize_and_screen(
        receipt,
        failure_receipt={
            "schema": receipt.get("schema", default_schema),
            "tier": receipt.get("tier", default_tier),
            "status": "blocked",
            "blocked_reason": "canary_in_receipt",
            "passed": False,
        },
        forbidden_values=forbidden_values,
    )
    write_checked_receipt(path, checked)
    if emit_stdout:
        emit_checked_stdout(checked)
    return checked.payload
