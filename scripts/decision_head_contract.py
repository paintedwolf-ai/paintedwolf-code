"""Shared structured release-role contract for decision heads and turn-kind veto.

Reads ``schemas/decision-release-roles.json`` using the Python standard library
so staging works cleanly in minimal environments including Nix. Parity with
typed Go values (``decide.HeadTurnLoad``, ``turnload.KindAnswerOnly``) and the
loaded decision catalog is enforced by Go contract tests.
"""

from __future__ import annotations

from functools import lru_cache
import json
from pathlib import Path
from typing import Iterable


def repo_root() -> Path:
    return Path(__file__).resolve().parent.parent


def default_contract_path() -> Path:
    return repo_root() / "schemas" / "decision-release-roles.json"


def _require_head_list(data: dict, key: str, *, allow_empty: bool = False) -> tuple[str, ...]:
    raw = data.get(key)
    if not isinstance(raw, list) or (not allow_empty and not raw):
        raise ValueError(f"decision release roles contract field {key!r} must be a list of head names")
    out: list[str] = []
    for item in raw:
        if not isinstance(item, str) or not item.strip():
            raise ValueError(f"decision release roles contract field {key!r} contains an invalid head name")
        if item in out:
            raise ValueError(f"decision release roles contract field {key!r} contains duplicate head {item!r}")
        out.append(item)
    return tuple(out)


@lru_cache(maxsize=8)
def _load_contract_cached(path_str: str) -> dict:
    path = Path(path_str)
    if not path.is_file():
        raise FileNotFoundError(f"decision release roles contract not found: {path}")
    data = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(data, dict) or data.get("version") != 1:
        raise ValueError(f"decision release roles contract {path} must be a version 1 JSON object")
    required = _require_head_list(data, "required_heads")
    optional = _require_head_list(data, "optional_heads", allow_empty=True)
    overlap = sorted(set(required) & set(optional))
    if overlap:
        raise ValueError(
            f"decision release roles contract lists head(s) as both required and optional: {', '.join(overlap)}"
        )
    preload_head = data.get("preload_head")
    if not isinstance(preload_head, str) or preload_head not in required:
        raise ValueError("decision release roles contract preload_head must be a member of required_heads")
    turn_kinds = _require_head_list(data, "turn_kinds")
    veto_kind = data.get("veto_kind")
    if not isinstance(veto_kind, str) or veto_kind not in turn_kinds:
        raise ValueError("decision release roles contract veto_kind must be a member of turn_kinds")
    return {
        "version": 1,
        "required_heads": required,
        "optional_heads": optional,
        "preload_head": preload_head,
        "turn_kinds": turn_kinds,
        "veto_kind": veto_kind,
    }


def load_contract(*, contract_path: Path | None = None) -> dict:
    """Load and validate the structured decision release-role contract."""
    path = contract_path if contract_path is not None else default_contract_path()
    return dict(_load_contract_cached(str(path.resolve())))


def preload_head_name(*, contract_path: Path | None = None) -> str:
    """Return the semantic preload head name (``decide.HeadTurnLoad``)."""
    return load_contract(contract_path=contract_path)["preload_head"]


def is_preload_head(name: str, *, contract_path: Path | None = None) -> bool:
    """Return True iff ``name`` is the semantic preload head role."""
    return name == preload_head_name(contract_path=contract_path)


def required_release_head_names(*, contract_path: Path | None = None) -> tuple[str, ...]:
    """Return the mandatory release head names independent of any manifest."""
    return load_contract(contract_path=contract_path)["required_heads"]


def required_release_heads(*, contract_path: Path | None = None) -> frozenset[str]:
    """Return the frozenset of mandatory release head names."""
    return frozenset(required_release_head_names(contract_path=contract_path))


def optional_release_head_names(*, contract_path: Path | None = None) -> tuple[str, ...]:
    """Return the optional release head names (``decide.HeadWebRank``)."""
    return load_contract(contract_path=contract_path)["optional_heads"]


def optional_release_heads(*, contract_path: Path | None = None) -> frozenset[str]:
    """Return the frozenset of optional release head names."""
    return frozenset(optional_release_head_names(contract_path=contract_path))


def allowed_release_heads(*, contract_path: Path | None = None) -> frozenset[str]:
    """Return all head names permitted in a decision release manifest."""
    return required_release_heads(contract_path=contract_path) | optional_release_heads(
        contract_path=contract_path
    )


def turn_kind_names(*, contract_path: Path | None = None) -> tuple[str, ...]:
    """Return declared turn decision kind names from the structured contract."""
    return load_contract(contract_path=contract_path)["turn_kinds"]


def veto_kind_name(
    *,
    contract_path: Path | None = None,
    declared_kinds: Iterable[str] | None = None,
) -> str:
    """Return the validated semantic veto turn-kind (``turnload.KindAnswerOnly``)."""
    target = load_contract(contract_path=contract_path)["veto_kind"]
    if declared_kinds is not None:
        declared = tuple(declared_kinds)
        if target not in declared:
            raise ValueError(
                f"veto kind {target!r} is not present in declared turn kinds ({', '.join(declared)})"
            )
    return target
