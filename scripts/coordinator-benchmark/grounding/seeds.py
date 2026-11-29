"""Deterministic seed identities for grounding cases."""

from __future__ import annotations

from dataclasses import dataclass
import hashlib
from typing import Any


BASE_SEEDS: tuple[str, str] = ("20261127", "3bb1464d")


def derive_seed(base_seed: str, family_id: str, instance_index: int) -> int:
    """Derive a deterministic 64-bit seed from (base_seed, family_id, index)."""
    if base_seed not in BASE_SEEDS:
        raise ValueError(f"Unsupported base_seed {base_seed!r}; expected one of {BASE_SEEDS}")
    if instance_index < 0:
        raise ValueError("instance_index must be non-negative")
    digest = hashlib.sha256(f"{base_seed}:{family_id}:{instance_index}".encode("utf-8")).digest()
    return int.from_bytes(digest[:8], "big")


@dataclass(frozen=True)
class SeedIdentity:
    base_seed: str
    family_id: str
    instance_index: int
    platform: str = "linux"

    def to_dict(self) -> dict[str, Any]:
        return {
            "base_seed": self.base_seed,
            "family_id": self.family_id,
            "instance_index": self.instance_index,
            "platform": self.platform,
        }

    @classmethod
    def from_dict(cls, data: dict[str, Any]) -> SeedIdentity:
        return cls(
            base_seed=str(data["base_seed"]),
            family_id=str(data["family_id"]),
            instance_index=int(data["instance_index"]),
            platform=str(data.get("platform", "linux")),
        )
