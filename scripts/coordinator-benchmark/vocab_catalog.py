"""Shared declared-vocabulary loader for repository tooling and benchmark oracles.

Reads closed wire enumerations and group properties from the generated JSON
artifact (``schemas/wire_vocabularies.generated.json``), alongside guidance/workflow
registries, provider metadata, decision catalogs, and SQLite schema checks.
"""

from __future__ import annotations

import json
import os
import re
import sqlite3
import sys
from functools import lru_cache
from pathlib import Path
from typing import Iterable, TypeVar

_BIALY_DIR = str(Path(__file__).resolve().parents[1] / "bialy")
if _BIALY_DIR not in sys.path:
    sys.path.insert(0, _BIALY_DIR)
import decision_head_contract  # noqa: E402


def repo_root() -> Path:
    return Path(__file__).resolve().parents[2]


def platform_catalog_directory() -> Path:
    return repo_root() / "lycaon/config/packs/painted-wolf/platform"


def host_catalog_directory() -> Path:
    return platform_catalog_directory() / "host"


def security_host_catalog_directory() -> Path:
    return repo_root() / "lycaon/config/packs/painted-wolf/security/host"


def native_tool_class(name: str) -> frozenset[str]:
    """Read a nonempty class of native tools from the same platform pack as the host."""
    import yaml

    path = platform_catalog_directory() / "tools/native-tools.yaml"
    members = yaml.safe_load(path.read_text(encoding="utf-8"))["tool_classes"][name]
    if (not isinstance(members, list) or not members
            or any(not isinstance(tool, str) or not tool or tool != tool.strip() for tool in members)
            or len(set(members)) != len(members)):
        raise ValueError(f"invalid native tool class {name!r}")
    return frozenset(members)


def _strip_yaml_scalar(raw: str) -> str:
    value = raw.strip()
    if not value:
        return ""
    if value[0] in ("'", '"') and len(value) >= 2 and value[-1] == value[0]:
        return value[1:-1]
    if " #" in value:
        value = value.split(" #", 1)[0].rstrip()
    return value


def wire_vocabularies_path() -> Path:
    override = os.environ.get("PW_WIRE_VOCABULARIES_PATH", "").strip()
    if override:
        return Path(override)
    return repo_root() / "schemas" / "wire_vocabularies.generated.json"


@lru_cache(maxsize=8)
def _load_wire_vocabularies_cached(path_str: str) -> dict:
    path = Path(path_str)
    if not path.is_file():
        raise FileNotFoundError(f"generated wire vocabulary catalog not found: {path}")
    data = json.loads(path.read_text(encoding="utf-8"))
    vocabs = data.get("vocabularies")
    if not isinstance(vocabs, dict) or not vocabs:
        raise ValueError(f"generated wire vocabulary catalog missing vocabularies mapping: {path}")
    return vocabs


def load_wire_vocabularies(*, catalog_path: Path | None = None) -> dict:
    path = catalog_path if catalog_path is not None else wire_vocabularies_path()
    return _load_wire_vocabularies_cached(str(path.resolve()))


def load_wire_enum(name: str, *, catalog_path: Path | None = None) -> tuple[str, ...]:
    """Return the ordered tuple of declared wire IDs for ``name``."""
    vocabs = load_wire_vocabularies(catalog_path=catalog_path)
    entry = vocabs.get(name)
    if not isinstance(entry, dict):
        raise FileNotFoundError(f"wire vocabulary declaration not found: {name}")
    values = entry.get("values")
    if not isinstance(values, list) or not values:
        raise ValueError(f"wire vocabulary {name!r} declared no values")
    return tuple(str(v) for v in values)


def load_wire_enum_set(name: str, *, catalog_path: Path | None = None) -> frozenset[str]:
    """Return the frozenset of declared wire IDs for ``name``."""
    return frozenset(load_wire_enum(name, catalog_path=catalog_path))


def load_wire_enum_group(
    name: str,
    group: str,
    *,
    catalog_path: Path | None = None,
) -> frozenset[str]:
    """Return the declared members of ``group`` on wire enum ``name``."""
    vocabs = load_wire_vocabularies(catalog_path=catalog_path)
    entry = vocabs.get(name)
    if not isinstance(entry, dict):
        raise FileNotFoundError(f"wire vocabulary declaration not found: {name}")
    groups = entry.get("groups")
    if not isinstance(groups, dict) or group not in groups:
        raise ValueError(f"wire vocabulary {name!r} has no declared group {group!r}")
    members = groups[group]
    if not isinstance(members, list) or not members:
        raise ValueError(f"wire vocabulary {name!r} group {group!r} has no members")
    declared = frozenset(str(v) for v in (entry.get("values") or ()))
    result = frozenset(str(m) for m in members)
    unknown = sorted(result - declared)
    if unknown:
        raise ValueError(f"wire vocabulary {name!r} group {group!r} references undeclared value(s): {', '.join(unknown)}")
    return result


def require_declared_members(
    name: str,
    members: Iterable[str],
    *,
    catalog_path: Path | None = None,
) -> frozenset[str]:
    """Validate that every member belongs to wire enum ``name`` and return a frozenset."""
    declared = load_wire_enum_set(name, catalog_path=catalog_path)
    result = frozenset(members)
    unknown = sorted(result - declared)
    if unknown:
        raise ValueError(
            f"undeclared {name} value(s): {', '.join(unknown)} "
            f"(declared: {', '.join(sorted(declared))})"
        )
    return result


def guidance_registry_path() -> Path:
    return repo_root() / "schemas" / "guidance_registry.json"


def approval_outcome_codes_path() -> Path:
    return security_host_catalog_directory() / "approval-outcome-codes.yaml"


def retired_policy_codes_path() -> Path:
    return host_catalog_directory() / "retired-policy-codes.yaml"


@lru_cache(maxsize=8)
def _load_guidance_registry_cached(path_str: str) -> dict:
    path = Path(path_str)
    if not path.is_file():
        raise FileNotFoundError(f"guidance registry not found: {path}")
    data = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(data, dict):
        raise ValueError(f"{path} must contain a JSON object")
    return data


def load_guidance_registry(*, registry_path: Path | None = None) -> dict:
    path = registry_path if registry_path is not None else guidance_registry_path()
    return _load_guidance_registry_cached(str(path.resolve()))


def load_guidance_hint_codes(*, registry_path: Path | None = None) -> frozenset[str]:
    path = registry_path if registry_path is not None else guidance_registry_path()
    registry = _load_guidance_registry_cached(str(path.resolve()))
    hint_codes_raw = registry.get("hint_codes")
    if not isinstance(hint_codes_raw, dict) or not hint_codes_raw:
        raise ValueError(f"{path} missing hint_codes mapping")
    hint_codes: set[str] = set()
    for key in hint_codes_raw.keys():
        if not isinstance(key, str) or not key or key != key.strip():
            raise ValueError(f"{path} contains invalid hint_code key: {key!r}")
        hint_codes.add(key)
    return frozenset(hint_codes)


def _parse_yaml_mapping_keys(path: Path, top_key: str, *, allow_empty: bool = False) -> frozenset[str]:
    if not path.is_file():
        raise FileNotFoundError(f"policy catalog not found: {path}")
    raw = path.read_text(encoding="utf-8")
    try:
        import yaml
    except ModuleNotFoundError:
        yaml = None

    if yaml is not None:
        doc = yaml.safe_load(raw)
        if not isinstance(doc, dict):
            raise ValueError(f"{path} must contain a top-level mapping")
        mapping = doc.get(top_key)
        if not isinstance(mapping, dict) or (not allow_empty and not mapping):
            raise ValueError(f"{path} missing {top_key!r} mapping")
        keys: set[str] = set()
        for key in mapping.keys():
            if not isinstance(key, str) or not key or key != key.strip():
                raise ValueError(f"{path} contains invalid {top_key!r} key: {key!r}")
            keys.add(key)
        return frozenset(keys)

    # Pure-Python fallback for environments without PyYAML: read 2-space indented mapping keys
    # directly under ``<top_key>:``.
    keys = set()
    found_section = False
    in_section = False
    for line in raw.splitlines():
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            continue
        indent = len(line) - len(line.lstrip(" "))
        if indent == 0:
            if stripped == f"{top_key}:":
                found_section = True
                in_section = True
                continue
            if stripped.startswith(f"{top_key}:") and stripped[len(top_key) + 1 :].strip() == "{}":
                found_section = True
                in_section = False
                continue
            if in_section:
                break
            continue
        if in_section and indent == 2 and ":" in stripped and not stripped.startswith("- "):
            key = _strip_yaml_scalar(stripped.split(":", 1)[0])
            if not key or key != key.strip():
                raise ValueError(f"{path} contains invalid {top_key!r} key: {key!r}")
            keys.add(key)
    if not found_section or (not allow_empty and not keys):
        raise ValueError(f"{path} missing {top_key!r} mapping")
    return frozenset(keys)


@lru_cache(maxsize=8)
def _load_policy_codes_catalog_cached(
    registry_path_str: str,
    outcomes_path_str: str,
    retired_path_str: str,
) -> tuple[frozenset[str], frozenset[str]]:
    hint_codes = load_guidance_hint_codes(registry_path=Path(registry_path_str))
    outcomes = _parse_yaml_mapping_keys(Path(outcomes_path_str), "approval_outcomes")
    retired = _parse_yaml_mapping_keys(Path(retired_path_str), "retired_codes", allow_empty=True)
    live = hint_codes | outcomes
    overlap = sorted(live & retired)
    if overlap:
        raise ValueError(f"retired policy code(s) also declared active: {', '.join(overlap)}")
    return live, retired


def _policy_catalog_paths(
    *,
    registry_path: Path | None = None,
    outcomes_path: Path | None = None,
    retired_path: Path | None = None,
) -> tuple[str, str, str]:
    reg = registry_path if registry_path is not None else guidance_registry_path()
    out = outcomes_path if outcomes_path is not None else approval_outcome_codes_path()
    ret = retired_path if retired_path is not None else retired_policy_codes_path()
    return str(reg.resolve()), str(out.resolve()), str(ret.resolve())


def load_approval_outcome_codes(*, outcomes_path: Path | None = None) -> frozenset[str]:
    """Return declared live approval outcome policy IDs from ``approval-outcome-codes.yaml``."""
    path = outcomes_path if outcomes_path is not None else approval_outcome_codes_path()
    return _parse_yaml_mapping_keys(path.resolve(), "approval_outcomes")


def load_retired_policy_codes(*, retired_path: Path | None = None) -> frozenset[str]:
    """Return retired policy IDs from ``retired-policy-codes.yaml``."""
    path = retired_path if retired_path is not None else retired_policy_codes_path()
    return _parse_yaml_mapping_keys(path.resolve(), "retired_codes", allow_empty=True)


def load_live_policy_codes(
    *,
    registry_path: Path | None = None,
    outcomes_path: Path | None = None,
    retired_path: Path | None = None,
) -> frozenset[str]:
    """Return all declared live policy IDs (guidance registry + approval outcomes)."""
    live, _ = _load_policy_codes_catalog_cached(
        *_policy_catalog_paths(
            registry_path=registry_path,
            outcomes_path=outcomes_path,
            retired_path=retired_path,
        )
    )
    return live


_PolicyCodeContainerT = TypeVar(
    "_PolicyCodeContainerT",
    tuple[str, ...],
    list[str],
    set[str],
    frozenset[str],
)


def _validate_live_policy_codes(
    codes: _PolicyCodeContainerT,
    *,
    registry_path: Path | None = None,
    outcomes_path: Path | None = None,
    retired_path: Path | None = None,
) -> _PolicyCodeContainerT:
    container_type = type(codes)
    if container_type not in (tuple, list, set, frozenset):
        raise TypeError(
            "require_live_policy_codes expects tuple, list, set, or frozenset; "
            f"got {container_type.__name__}"
        )
    if not codes:
        raise ValueError("require_live_policy_codes requires at least one policy code")
    for item in codes:
        if not isinstance(item, str) or not item or item != item.strip():
            raise ValueError(f"invalid policy code entry: {item!r}")

    live, retired = _load_policy_codes_catalog_cached(
        *_policy_catalog_paths(
            registry_path=registry_path,
            outcomes_path=outcomes_path,
            retired_path=retired_path,
        )
    )
    retired_hits = sorted({c for c in codes if c in retired})
    undeclared_hits = sorted({c for c in codes if c not in live and c not in retired})
    if retired_hits or undeclared_hits:
        parts: list[str] = []
        if retired_hits:
            parts.append(f"retired policy code(s): {', '.join(retired_hits)}")
        if undeclared_hits:
            parts.append(f"undeclared policy code(s): {', '.join(undeclared_hits)}")
        raise ValueError("; ".join(parts))
    return container_type(codes)


def require_live_policy_codes(codes: _PolicyCodeContainerT) -> _PolicyCodeContainerT:
    """Validate every member against stock live policy IDs while preserving container shape, order, and multiplicity.

    Accepts ``tuple``, ``list``, ``set``, or ``frozenset`` of live policy IDs declared in
    ``schemas/guidance_registry.json`` or ``approval-outcome-codes.yaml``. Fails closed on
    empty containers, non-string or untrimmed entries, retired policy codes, or unknown symbols.
    Always validates against the repository's stock catalogs (no path-override parameters).
    """
    return _validate_live_policy_codes(codes)


def require_guidance_codes(*codes: str) -> tuple[str, ...]:
    """Keep a scenario's expected refusals independent while checking their published identities."""
    unknown = set(codes) - load_guidance_hint_codes()
    if unknown:
        raise ValueError(f"undeclared guidance codes: {sorted(unknown)}")
    return codes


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
    path = host_catalog_directory() / "providers.yaml"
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
    path = host_catalog_directory() / "decision-release.json"
    return json.loads(path.read_text(encoding="utf-8"))


@lru_cache(maxsize=1)
def decision_head_names() -> tuple[str, ...]:
    """Return declared decision head names from ``decision-release.json``."""
    heads = load_decision_release().get("heads")
    if not isinstance(heads, dict) or not heads:
        raise ValueError("decision-release.json missing heads mapping")
    return tuple(str(k) for k in heads.keys())


def decision_kind_names() -> tuple[str, ...]:
    """Return declared turn decision kind names from the structured release-role contract."""
    return decision_head_contract.turn_kind_names()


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


def worker_terminal_statuses(*, catalog_path: Path | None = None) -> frozenset[str]:
    """Terminal ``WorkerStatus`` group from the generated wire vocabulary catalog."""
    return load_wire_enum_group("WorkerStatus", "terminal", catalog_path=catalog_path)


def worker_unsuccessful(status: str) -> bool:
    """Pollers must not accept a child session from an unknown or failed job."""
    require_declared_members("WorkerStatus", (status,))
    return status in load_wire_enum_group("WorkerStatus", "unsuccessful")


def worker_canceled_status(*, catalog_path: Path | None = None) -> str:
    """Declared canceled status from ``WorkerStatus``."""
    return next(iter(require_declared_members("WorkerStatus", ("canceled",), catalog_path=catalog_path)))


def session_settled_statuses(*, catalog_path: Path | None = None) -> frozenset[str]:
    """Settled ``SessionStatus`` group from the generated wire vocabulary catalog."""
    return load_wire_enum_group("SessionStatus", "settled", catalog_path=catalog_path)


def session_active_statuses(*, catalog_path: Path | None = None) -> frozenset[str]:
    """Working ``SessionStatus`` group from the generated wire vocabulary catalog."""
    return load_wire_enum_group("SessionStatus", "working", catalog_path=catalog_path)


def checkpoint_pending_statuses(*, catalog_path: Path | None = None) -> frozenset[str]:
    """Open ``CheckpointStatus`` group from the generated wire vocabulary catalog."""
    return load_wire_enum_group("CheckpointStatus", "open", catalog_path=catalog_path)


def checkpoint_terminal_statuses(*, catalog_path: Path | None = None) -> frozenset[str]:
    """Terminal ``CheckpointStatus`` group from the generated wire vocabulary catalog."""
    return load_wire_enum_group("CheckpointStatus", "terminal", catalog_path=catalog_path)


def provider_transient_error_codes(*, catalog_path: Path | None = None) -> frozenset[str]:
    """Transient provider ``ApiErrorCode`` group from the generated wire vocabulary catalog."""
    return load_wire_enum_group("ApiErrorCode", "provider_transient", catalog_path=catalog_path)


def source_write_change_ops(*, catalog_path: Path | None = None) -> frozenset[str]:
    """Write ``SourceChangeOp`` group from the generated wire vocabulary catalog."""
    return load_wire_enum_group("SourceChangeOp", "write", catalog_path=catalog_path)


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


@lru_cache(maxsize=1)
def model_eligibility_roles() -> tuple[str, ...]:
    """Every eligible routing slot has a required property in the public model contract."""
    import yaml

    path = repo_root() / "docs/openapi/components/schemas/settings/models.yaml"
    schema = yaml.safe_load(path.read_text(encoding="utf-8"))["components"]["schemas"]["ModelRoleEligibilitySet"]
    roles = schema["required"]
    if (not isinstance(roles, list) or not roles or schema.get("additionalProperties") is not False
            or any(not isinstance(role, str) or not role.strip() for role in roles)
            or len(set(roles)) != len(roles) or set(roles) != set(schema["properties"])):
        raise ValueError("invalid ModelRoleEligibilitySet")
    return tuple(roles)


def approval_grant_scopes() -> frozenset[str]:
    """Read the inline approval inventory contract, outside generated wire groups."""
    import yaml

    path = repo_root() / "docs/openapi/components/schemas/settings/approvals.yaml"
    schemas = yaml.safe_load(path.read_text(encoding="utf-8"))["components"]["schemas"]
    scope = schemas["ApprovalGrantScope"]
    values = scope.get("enum")
    if (scope.get("type") != "string" or not isinstance(values, list) or not values
            or any(not isinstance(item, str) or not item.strip() for item in values)
            or len(set(values)) != len(values)):
        raise ValueError("invalid ApprovalGrantScope enumeration")
    return frozenset(values)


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
