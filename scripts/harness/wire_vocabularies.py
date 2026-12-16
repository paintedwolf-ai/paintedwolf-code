"""Read declared wire values and group membership from the generated catalog."""

from __future__ import annotations

import json
from functools import lru_cache
from pathlib import Path


def wire_vocabularies_path() -> Path:
    return Path(__file__).resolve().parents[2] / "schemas" / "wire_vocabularies.generated.json"


@lru_cache(maxsize=8)
def _load_wire_vocabularies_cached(path_str: str) -> dict:
    path = Path(path_str)
    if not path.is_file():
        raise FileNotFoundError(f"generated wire vocabulary catalog not found: {path}")
    data = json.loads(path.read_text(encoding="utf-8"))
    vocabs = data.get("vocabularies") if isinstance(data, dict) else None
    if not isinstance(vocabs, dict) or not vocabs:
        raise ValueError(f"generated wire vocabulary catalog missing vocabularies mapping: {path}")
    return vocabs


def _declaration(name: str, catalog_path: Path | None) -> dict:
    path = catalog_path if catalog_path is not None else wire_vocabularies_path()
    entry = _load_wire_vocabularies_cached(str(path.resolve())).get(name)
    if not isinstance(entry, dict):
        raise FileNotFoundError(f"wire vocabulary declaration not found: {name}")
    return entry


def _members(name: str, values: object) -> tuple[str, ...]:
    if (not isinstance(values, list) or not values
            or any(not isinstance(v, str) or not v or v != v.strip() for v in values)
            or len(set(values)) != len(values)):
        raise ValueError(f"wire vocabulary {name!r} requires distinct nonempty string members")
    return tuple(values)


def load_wire_enum_set(name: str, *, catalog_path: Path | None = None) -> frozenset[str]:
    entry = _declaration(name, catalog_path)
    return frozenset(_members(name, entry.get("values")))


def load_wire_enum_group(
    name: str,
    group: str,
    *,
    catalog_path: Path | None = None,
) -> frozenset[str]:
    entry = _declaration(name, catalog_path)
    groups = entry.get("groups")
    if not isinstance(groups, dict) or group not in groups:
        raise ValueError(f"wire vocabulary {name!r} has no declared group {group!r}")
    declared = _members(name, entry.get("values"))
    result = frozenset(_members(f"{name}.{group}", groups[group]))
    unknown = sorted(result.difference(declared))
    if unknown:
        raise ValueError(f"wire vocabulary {name!r} group {group!r} references undeclared value(s): {', '.join(unknown)}")
    return result
