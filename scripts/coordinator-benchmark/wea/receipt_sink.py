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
    """Serialize an allowlisted public receipt once and screen those exact serialized bytes.

    Public receipt projection contract:
    - When ``allowlist`` is supplied, only allowlisted keys are projected before serialization.
    - The exact ASCII-JSON bytes returned in ``CheckedReceipt.raw_bytes`` are screened against
      ``CANARY_PREFIX`` and every raw/encoded spelling of ``forbidden_values``.
    - On screening failure, this function fails closed: it serializes and screens
      ``failure_receipt`` (projected through ``allowlist`` when provided) and returns those
      checked bytes with ``screened_clean=False``; if ``failure_receipt`` is empty or fails
      screening, it falls back to ``_HARDCODED_MINIMAL_FAILURE``, and raises ``ValueError``
      if even that hardcoded minimal receipt fails screening so tainted bytes are never returned.
    """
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


PUBLIC_NATIVE_RECEIPT_KEYS: tuple[str, ...] = (
    "schema",
    "tier",
    "status",
    "blocked_reason",
    "stderr_tail",
    "app_bin",
    "app_bin_sha256",
    "app_pid",
    "engine_pid",
    "engine_boot_ready",
    "host_processes",
    "owned_window_id",
    "owned_window_number",
    "pid",
    "window_title",
    "webkit_version",
    "session_id",
    "isolated_profile_dir",
    "seeded_store_db",
    "seeded_store_db_sha256",
    "onboarding_dismiss_attempted",
    "onboarding_dismiss_confirmed",
    "onboarding_step2_sha256",
    "onboarding_dismiss_events",
    "navigation_events",
    "chat_opened",
    "atspi_home_nodes",
    "atspi_chat_nodes",
    "app_alive_after",
    "keyboard_event",
    "keyboard_events",
    "keyboard_steps",
    "focus_before",
    "focus_after",
    "focus_changed",
    "focus_transition",
    "atspi_before",
    "atspi_after_step1",
    "atspi_after",
    "atspi_observed",
    "atspi_focus_changed",
    "screenshot",
    "screenshot_before_path",
    "screenshot_before_sha256",
    "screenshot_before_bytes",
    "screenshot_path",
    "screenshot_sha256",
    "screenshot_bytes",
    "screenshot_changed",
    "screenshot_dimensions",
    "screenshot_tool",
    "api_readback",
    "live_api_readback",
    "provenance",
    "passed",
)


def canary_failure_receipt(
    receipt: Mapping[str, Any],
    *,
    default_schema: str | None = None,
    default_tier: str | None = None,
) -> dict[str, Any]:
    """Build the blocked fallback receipt used when a canary leaks into output."""
    schema = receipt.get("schema") or default_schema
    tier = receipt.get("tier") or default_tier
    if not isinstance(schema, str) or not schema.strip() or not isinstance(tier, str) or not tier.strip():
        raise ValueError("canary failure receipt requires explicit schema and tier")
    return {
        "schema": schema,
        "tier": tier,
        "status": "blocked",
        "blocked_reason": "canary_in_receipt",
        "passed": False,
    }


def _validate_native_receipt_identity(
    receipt: Mapping[str, Any],
    *,
    default_schema: str | None,
    default_tier: str | None,
    expected_schema: str | None = None,
    expected_tier: str | None = None,
) -> tuple[str, str]:
    """Require explicit native schema/tier, enforce optional expected identity, and reject browser proof."""
    raw_schema = receipt.get("schema")
    raw_tier = receipt.get("tier")
    if "schema" in receipt and raw_schema is not None and (not isinstance(raw_schema, str) or not raw_schema.strip()):
        raise ValueError("native receipt schema must be a non-empty string when present")
    if "tier" in receipt and raw_tier is not None and (not isinstance(raw_tier, str) or not raw_tier.strip()):
        raise ValueError("native receipt tier must be a non-empty string when present")

    schema = raw_schema.strip() if isinstance(raw_schema, str) and raw_schema.strip() else (
        default_schema.strip() if isinstance(default_schema, str) and default_schema.strip() else ""
    )
    tier = raw_tier.strip() if isinstance(raw_tier, str) and raw_tier.strip() else (
        default_tier.strip() if isinstance(default_tier, str) and default_tier.strip() else ""
    )
    if not schema or not tier:
        raise ValueError(
            "emit_native_receipt requires explicit schema and tier; refusing to default to a native schema"
        )
    if (
        schema.startswith("wea-desktop-browser-")
        or tier == "desktop-browser"
        or receipt.get("is_tauri_runtime") is False
        or (isinstance(receipt.get("browser_name"), str) and bool(receipt.get("browser_name").strip()))
    ):
        raise ValueError(
            f"browser-driven receipt ({schema!r}, tier={tier!r}) cannot be emitted as native desktop proof"
        )
    if expected_schema is not None and schema != expected_schema:
        raise ValueError(
            f"native receipt schema {schema!r} does not match expected schema {expected_schema!r}"
        )
    if expected_tier is not None and tier != expected_tier:
        raise ValueError(
            f"native receipt tier {tier!r} does not match expected tier {expected_tier!r}"
        )
    return schema, tier


def screen_native_receipt(
    receipt: Mapping[str, Any],
    *,
    default_schema: str | None = None,
    default_tier: str | None = None,
    expected_schema: str | None = None,
    expected_tier: str | None = None,
    allowlist: Iterable[str] = PUBLIC_NATIVE_RECEIPT_KEYS,
    forbidden_values: Iterable[str] = (),
) -> CheckedReceipt:
    """Validate native identity, project resolved schema/tier, and screen an allowlisted receipt."""
    schema, tier = _validate_native_receipt_identity(
        receipt,
        default_schema=default_schema,
        default_tier=default_tier,
        expected_schema=expected_schema,
        expected_tier=expected_tier,
    )
    normalized = {**receipt, "schema": schema, "tier": tier}
    checked = serialize_and_screen(
        normalized,
        failure_receipt=canary_failure_receipt(
            normalized,
            default_schema=schema,
            default_tier=tier,
        ),
        allowlist=allowlist,
        forbidden_values=forbidden_values,
    )
    if checked.payload.get("passed") is True and (
        checked.payload.get("schema") != schema or checked.payload.get("tier") != tier
    ):
        raise ValueError("passing native receipt failed to retain validated schema and tier after projection")
    return checked


def emit_native_receipt(
    path: pathlib.Path,
    receipt: Mapping[str, Any],
    *,
    default_schema: str | None = None,
    default_tier: str | None = None,
    expected_schema: str | None = None,
    expected_tier: str | None = None,
    allowlist: Iterable[str] = PUBLIC_NATIVE_RECEIPT_KEYS,
    forbidden_values: Iterable[str] = (),
    emit_stdout: bool = False,
) -> dict[str, Any]:
    """Serialize, screen, persist, and optionally emit an allowlisted native desktop receipt."""
    checked = screen_native_receipt(
        receipt,
        default_schema=default_schema,
        default_tier=default_tier,
        expected_schema=expected_schema,
        expected_tier=expected_tier,
        allowlist=allowlist,
        forbidden_values=forbidden_values,
    )
    write_checked_receipt(path, checked)
    if emit_stdout:
        emit_checked_stdout(checked)
    return checked.payload


def emit_tb10_manifest(
    path: pathlib.Path,
    *,
    selected_count: int,
    variant_results: Iterable[tuple[Mapping[str, Any], Mapping[str, Any]]],
    provenance: Mapping[str, Any],
    forbidden_values: Iterable[str] = (),
    emit_stdout: bool = False,
) -> dict[str, Any]:
    """Build, screen, persist, and optionally emit a TB10 manifest safely from checked variant receipts."""
    pairs = list(variant_results)
    passed_count = sum(1 for _, r in pairs if r.get("passed"))
    failed_count = len(pairs) - passed_count
    families = sorted({r.get("family") or var["family"] for var, r in pairs})
    manifest = {
        "schema": "wea-tb10-manifest-v1",
        "card": "TB10",
        "families": families,
        "planned_count": selected_count,
        "executed_count": len(pairs),
        "passed_count": passed_count,
        "failed_count": failed_count,
        "all_passed": failed_count == 0 and len(pairs) == selected_count,
        "provenance": provenance,
        "variants": [
            {
                "variant_id": r.get("variant_id", var["id"]),
                "family": r.get("family", var["family"]),
                "verdict": r.get("verdict", "fail"),
                "passed": bool(r.get("passed", False)),
                "failure_reasons": list(
                    r.get("failure_reasons")
                    if "failure_reasons" in r
                    else ([r["blocked_reason"]] if r.get("blocked_reason") else ["canary_in_projected_receipt"])
                ),
                "sqlite_total_rows": (r.get("episode") or {}).get("sqlite_total_rows", 0),
                "captured_request_count": len((r.get("episode") or {}).get("captured_requests") or []),
                "receipt_path": r.get("receipt_path", ""),
                "receipt_sha256": r.get("receipt_sha256", ""),
                "screenshot_before_sha256": (r.get("native_den") or {}).get("screenshot_before_sha256", ""),
                "screenshot_sha256": (r.get("native_den") or {}).get("screenshot_sha256", ""),
                "screenshot_changed": (r.get("native_den") or {}).get("screenshot_changed", False),
                "atspi_focus_changed": (r.get("native_den") or {}).get("atspi_focus_changed", False),
            }
            for var, r in pairs
        ],
    }
    failure_manifest = {
        "schema": "wea-tb10-manifest-v1",
        "card": "TB10",
        "families": families,
        "planned_count": selected_count,
        "executed_count": len(pairs),
        "passed_count": 0,
        "failed_count": len(pairs),
        "all_passed": False,
        "status": "blocked",
        "blocked_reason": "canary_in_manifest",
        "variants": [],
    }
    checked = serialize_and_screen(manifest, failure_receipt=failure_manifest, forbidden_values=forbidden_values)
    write_checked_receipt(path, checked)
    if emit_stdout:
        emit_checked_stdout(checked)
    return checked.payload
