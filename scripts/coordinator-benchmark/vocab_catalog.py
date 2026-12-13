"""Shared declared-vocabulary loader for repository tooling and benchmark oracles.

Reads closed enumerations, registries, provider metadata, decision catalogs,
and SQLite schema declarations from their single source of truth on disk
without requiring third-party YAML packages.
"""

from __future__ import annotations

import json
import re
import sqlite3
from functools import lru_cache
from pathlib import Path
from typing import Iterable


def repo_root() -> Path:
    return Path(__file__).resolve().parents[2]


def _strip_yaml_scalar(raw: str) -> str:
    value = raw.strip()
    if not value:
        return ""
    if value[0] in ("'", '"') and len(value) >= 2 and value[-1] == value[0]:
        return value[1:-1]
    if " #" in value:
        value = value.split(" #", 1)[0].rstrip()
    return value


@lru_cache(maxsize=None)
def load_wire_enum_entries(name: str) -> tuple[dict[str, str], ...]:
    """Parse ``docs/openapi/vocab/<name>.yaml`` and return ordered value entries."""
    path = repo_root() / "docs" / "openapi" / "vocab" / f"{name}.yaml"
    if not path.is_file():
        raise FileNotFoundError(f"wire vocabulary declaration not found: {path}")
    entries: list[dict[str, str]] = []
    in_values = False
    current: dict[str, str] | None = None
    for raw_line in path.read_text(encoding="utf-8").splitlines():
        stripped = raw_line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        indent = len(raw_line) - len(raw_line.lstrip(" "))
        if indent == 0:
            if stripped == "values:":
                in_values = True
                continue
            if in_values:
                break
            continue
        if not in_values:
            continue
        if stripped.startswith("- "):
            if current is not None:
                entries.append(current)
            current = {}
            rest = stripped[2:].strip()
            if ":" in rest:
                key, val = rest.split(":", 1)
                current[key.strip()] = _strip_yaml_scalar(val)
        elif current is not None and ":" in stripped:
            key, val = stripped.split(":", 1)
            current[key.strip()] = _strip_yaml_scalar(val)
    if current is not None:
        entries.append(current)
    if not entries:
        raise ValueError(f"wire vocabulary {name!r} declared no values in {path}")
    for entry in entries:
        if not entry.get("id"):
            raise ValueError(f"wire vocabulary {name!r} has an entry without id in {path}")
    return tuple(entries)


@lru_cache(maxsize=None)
def load_wire_enum(name: str) -> tuple[str, ...]:
    """Return the ordered tuple of declared wire IDs for ``name``."""
    return tuple(entry["id"] for entry in load_wire_enum_entries(name))


@lru_cache(maxsize=None)
def load_wire_enum_set(name: str) -> frozenset[str]:
    """Return the frozenset of declared wire IDs for ``name``."""
    return frozenset(load_wire_enum(name))


def require_declared_members(name: str, members: Iterable[str]) -> frozenset[str]:
    """Validate that every member belongs to wire enum ``name`` and return a frozenset."""
    declared = load_wire_enum_set(name)
    result = frozenset(members)
    unknown = sorted(result - declared)
    if unknown:
        raise ValueError(
            f"undeclared {name} value(s): {', '.join(unknown)} "
            f"(declared: {', '.join(sorted(declared))})"
        )
    return result


@lru_cache(maxsize=1)
def load_guidance_registry() -> dict:
    path = repo_root() / "schemas" / "guidance_registry.json"
    return json.loads(path.read_text(encoding="utf-8"))


@lru_cache(maxsize=1)
def load_guidance_hint_codes() -> frozenset[str]:
    registry = load_guidance_registry()
    hint_codes = registry.get("hint_codes")
    if not isinstance(hint_codes, dict) or not hint_codes:
        raise ValueError("schemas/guidance_registry.json missing hint_codes mapping")
    return frozenset(str(k) for k in hint_codes.keys())


def guidance_codes_with_prefix(*prefixes: str) -> frozenset[str]:
    codes = load_guidance_hint_codes()
    matched = frozenset(c for c in codes if any(c.startswith(p) for p in prefixes))
    if not matched:
        raise ValueError(f"no guidance hint_codes matched prefixes {prefixes!r}")
    return matched


def guidance_codes_by_emit(emit: str) -> frozenset[str]:
    """Return all declared hint_codes whose ``emit`` field equals ``emit``."""
    hint_codes = load_guidance_registry().get("hint_codes") or {}
    matched = frozenset(
        str(code)
        for code, meta in hint_codes.items()
        if isinstance(meta, dict) and meta.get("emit") == emit
    )
    if not matched:
        raise ValueError(f"no guidance hint_codes declared with emit={emit!r}")
    return matched


def guidance_emit_family(code: str) -> str:
    """Return the declared ``emit`` family for ``code`` from ``guidance_registry.json``."""
    hint_codes = load_guidance_registry().get("hint_codes") or {}
    meta = hint_codes.get(code)
    if isinstance(meta, dict):
        emit = str(meta.get("emit") or "").strip()
        if emit:
            return emit
    return "other"


@lru_cache(maxsize=1)
def load_workflow_vocabulary() -> tuple[dict, ...]:
    path = repo_root() / "schemas" / "workflow_vocabulary.json"
    data = json.loads(path.read_text(encoding="utf-8"))
    entries = data.get("entries")
    if not isinstance(entries, list) or not entries:
        raise ValueError("schemas/workflow_vocabulary.json missing entries list")
    return tuple(entries)


@lru_cache(maxsize=1)
def load_providers_catalog() -> tuple[dict[str, object], ...]:
    """Parse ``providers:`` entries from the host providers catalog YAML."""
    path = (
        repo_root()
        / "lycaon"
        / "config"
        / "packs"
        / "painted-wolf"
        / "platform"
        / "host"
        / "providers.yaml"
    )
    if not path.is_file():
        raise FileNotFoundError(f"providers catalog not found: {path}")
    entries: list[dict[str, object]] = []
    in_providers = False
    current: dict[str, object] | None = None
    for raw_line in path.read_text(encoding="utf-8").splitlines():
        stripped = raw_line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        indent = len(raw_line) - len(raw_line.lstrip(" "))
        if indent == 0:
            if stripped == "providers:":
                in_providers = True
                continue
            if in_providers:
                break
            continue
        if not in_providers:
            continue
        if indent == 2 and stripped.startswith("- "):
            if current is not None:
                entries.append(current)
            current = {}
            rest = stripped[2:].strip()
            if ":" in rest:
                key, val = rest.split(":", 1)
                current[key.strip()] = _parse_simple_yaml_value(val)
        elif indent == 4 and current is not None and ":" in stripped:
            key, val = stripped.split(":", 1)
            current[key.strip()] = _parse_simple_yaml_value(val)
    if current is not None:
        entries.append(current)
    if not entries:
        raise ValueError(f"no providers declared in {path}")
    return tuple(entries)


def _parse_simple_yaml_value(raw: str) -> object:
    scalar = _strip_yaml_scalar(raw)
    if scalar == "true":
        return True
    if scalar == "false":
        return False
    return scalar


@lru_cache(maxsize=1)
def all_provider_kinds() -> frozenset[str]:
    return frozenset(
        str(entry["kind"]) for entry in load_providers_catalog() if entry.get("kind")
    )


@lru_cache(maxsize=1)
def local_provider_kinds() -> frozenset[str]:
    return frozenset(
        str(entry["kind"])
        for entry in load_providers_catalog()
        if entry.get("kind")
        and (
            entry.get("local_free") is True
            or entry.get("http_retry_profile") == "local-runtime"
        )
    )


@lru_cache(maxsize=1)
def cloud_provider_kinds() -> frozenset[str]:
    return all_provider_kinds() - local_provider_kinds()


@lru_cache(maxsize=1)
def load_decision_release() -> dict:
    path = (
        repo_root()
        / "lycaon"
        / "config"
        / "packs"
        / "painted-wolf"
        / "platform"
        / "host"
        / "decision-release.json"
    )
    return json.loads(path.read_text(encoding="utf-8"))


@lru_cache(maxsize=1)
def decision_head_names() -> tuple[str, ...]:
    """Return declared decision head names from ``decision-release.json``."""
    heads = load_decision_release().get("heads")
    if not isinstance(heads, dict) or not heads:
        raise ValueError("decision-release.json missing heads mapping")
    return tuple(str(k) for k in heads.keys())


@lru_cache(maxsize=1)
def decision_kind_names() -> tuple[str, ...]:
    """Return declared turn decision kind options from ``decisions.yaml``."""
    path = (
        repo_root()
        / "lycaon"
        / "config"
        / "packs"
        / "painted-wolf"
        / "platform"
        / "host"
        / "decisions.yaml"
    )
    if not path.is_file():
        raise FileNotFoundError(f"decisions catalog not found: {path}")
    kinds: list[str] = []
    in_turn = False
    in_kind = False
    in_options = False
    for raw_line in path.read_text(encoding="utf-8").splitlines():
        stripped = raw_line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        indent = len(raw_line) - len(raw_line.lstrip(" "))
        if indent == 0:
            in_turn = stripped == "turn:"
            in_kind = False
            in_options = False
            continue
        if not in_turn:
            continue
        if indent == 2:
            in_kind = stripped == "kind:"
            in_options = False
            continue
        if not in_kind:
            continue
        if indent == 4:
            in_options = stripped == "options:"
            continue
        if indent == 6 and in_options and ":" in stripped:
            key = stripped.split(":", 1)[0].strip()
            if key and key not in kinds:
                kinds.append(key)
    if not kinds:
        raise ValueError(f"no turn.kind.options declared in {path}")
    return tuple(kinds)


@lru_cache(maxsize=1)
def nativegen_tier_ids() -> tuple[str, ...]:
    """Read declared nativegen model tier IDs from ``tiers.go``."""
    path = (
        repo_root()
        / "lycaon"
        / "internal"
        / "llm"
        / "providers"
        / "nativegen"
        / "tiers.go"
    )
    text = path.read_text(encoding="utf-8")
    # DefaultModelID constant may be in another file in package nativegen; read it too.
    default_id = ""
    for go_file in path.parent.glob("*.go"):
        if go_file.name.endswith("_test.go"):
            continue
        m = re.search(r'DefaultModelID\s*=\s*"([^"]+)"', go_file.read_text(encoding="utf-8"))
        if m:
            default_id = m.group(1)
            break
    ids: list[str] = []
    block_match = re.search(r"var\s+tiers\s*=\s*\[\.\.\.\]tier\s*\{(.*?)\n\}", text, re.S)
    if not block_match:
        raise ValueError(f"could not locate tiers table in {path}")
    for line in block_match.group(1).splitlines():
        m_default = re.search(r"\{\s*DefaultModelID\s*,", line)
        if m_default and default_id:
            if default_id not in ids:
                ids.append(default_id)
            continue
        m_str = re.search(r'\{\s*"([^"]+)"\s*,', line)
        if m_str:
            val = m_str.group(1)
            if val not in ids:
                ids.append(val)
    if not ids:
        raise ValueError(f"no nativegen tier IDs parsed from {path}")
    return tuple(ids)


@lru_cache(maxsize=1)
def nativegen_tier_short_names() -> tuple[str, ...]:
    """Return short tier labels (e.g. ``e4b``, ``12b``, ``26b``) from declared nativegen IDs."""
    shorts: list[str] = []
    for model_id in nativegen_tier_ids():
        m = re.search(r"gemma4-([a-z0-9]+)-paintedwolf$", model_id)
        short = m.group(1) if m else model_id
        if short not in shorts:
            shorts.append(short)
    return tuple(shorts)


def worker_terminal_statuses() -> frozenset[str]:
    """Terminal ``WorkerStatus`` values (validated against ``WorkerStatus.yaml``)."""
    return require_declared_members("WorkerStatus", ("complete", "failed", "canceled"))


def worker_canceled_status() -> str:
    """Declared canceled status from ``WorkerStatus.yaml``."""
    return next(iter(require_declared_members("WorkerStatus", ("canceled",))))


def session_settled_statuses() -> frozenset[str]:
    """Settled ``SessionStatus`` values (validated against ``SessionStatus.yaml``)."""
    return require_declared_members("SessionStatus", ("idle", "error"))


def session_active_statuses() -> frozenset[str]:
    """Non-settled ``SessionStatus`` values (validated against ``SessionStatus.yaml``)."""
    return load_wire_enum_set("SessionStatus") - session_settled_statuses()


def checkpoint_pending_statuses() -> frozenset[str]:
    return require_declared_members("CheckpointStatus", ("pending",))


def checkpoint_terminal_statuses() -> frozenset[str]:
    return load_wire_enum_set("CheckpointStatus") - checkpoint_pending_statuses()


def provider_transient_error_codes() -> frozenset[str]:
    """Provider availability error codes validated against ``ApiErrorCode.yaml``."""
    return require_declared_members(
        "ApiErrorCode",
        (
            "provider_rate_limited",
            "provider_overloaded",
            "provider_server_error",
            "provider_silent",
            "provider_unreachable",
        ),
    )


def require_sqlite_columns(
    conn: sqlite3.Connection,
    table: str,
    required: Iterable[str],
) -> frozenset[str]:
    """Verify every required column exists on ``table``; raise if any is missing."""
    rows = conn.execute(f"PRAGMA table_info({table})").fetchall()
    present = frozenset(str(row[1]) for row in rows)
    missing = sorted(set(required) - present)
    if missing:
        raise RuntimeError(
            f"SQLite table {table!r} is missing required column(s): {', '.join(missing)}"
        )
    return present


def load_tool_schema_properties(path: Path) -> dict:
    """Load the ``schema.properties`` mapping from a shipped tool YAML file."""
    import yaml

    doc = yaml.safe_load(path.read_text(encoding="utf-8")) or {}
    return (doc.get("schema") or doc.get("parameters") or doc).get("properties") or {}


def watch_capacity_code(codes: Iterable[object]) -> str:
    """Return the first declared WATCH_* guidance code in ``codes``, or empty string."""
    declared = guidance_codes_with_prefix("WATCH_")
    return next((c for c in codes if isinstance(c, str) and c in declared), "")


def shipped_watch_contract(watch_yaml: Path) -> tuple[set[str], set[str], set[str]]:
    """Return ``(prop_names, delivery_enum, condition_kinds)`` from shipped ``watch.yaml``."""
    props = load_tool_schema_properties(watch_yaml)
    delivery = set(((props.get("delivery") or {}).get("enum")) or ())
    kinds = set(
        (((props.get("conditions") or {}).get("items") or {}).get("properties") or {})
        .get("kind", {})
        .get("enum")
        or ()
    )
    return set(props.keys()), delivery, kinds
