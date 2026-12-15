"""Fields shared by Nix cache construction and closed admission."""

from __future__ import annotations

from typing import TypedDict


class SourceRequest(TypedDict):
    schema_version: int
    version: str
    application_commit: str
    flake_lock_sha256: str
    system: str
    outputs: list[str]


class CacheRequest(SourceRequest):
    mode: str
    cache_prefix: str


class CacheTrust(TypedDict):
    schema_version: int
    mode: str
    public_keys: list[str]


class ClosureEntry(TypedDict):
    nar_hash: str
    nar_bytes: int
    references: list[str]
    derivation: str | None


class ObjectRecord(TypedDict):
    name: str
    phase: str
    bytes: int
    sha256: str
    content_type: str
    cache_control: str


class ConstructionReport(TypedDict):
    schema_version: int
    status: str
    request: CacheRequest
    public_keys: list[str]
    nix_version: str
    closure_sha256: str
    closure: dict[str, ClosureEntry]
    derivations: dict
    objects: list[ObjectRecord]
    upstream_dependencies: list
    dependency_policy: str


def withdrawal_action(row: dict) -> dict:
    """The public action shared by halt preparation and the completed receipt."""
    return {"version": row["version"], "system": row["system"], "action": row["action"]}


class Withdrawal(TypedDict):
    schema_version: int
    request: CacheRequest
    withdrawn: bool


# A copied NAR must preserve its contents and references. The build
# derivation is provenance from the source store and may be absent in a copy.
def same_nar(original: ClosureEntry, observed: ClosureEntry) -> bool:
    return (original["nar_hash"] == observed["nar_hash"]
            and original["nar_bytes"] == observed["nar_bytes"]
            and original["references"] == observed["references"])
