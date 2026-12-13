"""IS01 indexed-command-search oracle corpus and CF06/CF07 reference case definitions."""

from __future__ import annotations

from dataclasses import dataclass
import hashlib
from pathlib import Path
import random


IS01_SCALE_SEED = 701


@dataclass(frozen=True)
class ScaleTreeSpec:
    seed: int
    dirs: int
    files_per_dir: int
    target_count: int
    shared_prefix_decl: int
    target_paths: tuple[str, ...]
    prefix_decl_paths: tuple[str, ...]
    fixture_sha256: str


def build_scale_tree_spec(
    *,
    dirs: int = 1000,
    files_per_dir: int = 100,
    target_count: int = 10,
    shared_prefix_decl: int = 250,
    seed: int = IS01_SCALE_SEED,
) -> ScaleTreeSpec:
    """Return the deterministic seed-701 scale tree layout shared by CF06/CF07."""
    rng = random.Random(seed)
    order = list(range(dirs))
    rng.shuffle(order)
    target_dirs = {d: idx for idx, d in enumerate(order[:target_count])}

    h = hashlib.sha256()
    targets: list[str] = []
    prefix_decls: list[str] = []
    seq = 0
    for d in range(dirs):
        dir_rel = f"d{d:04d}"
        t_idx = target_dirs.get(d)
        for f in range(files_per_dir):
            if t_idx is not None and f == 0:
                name = f"crossbar_target_{t_idx:02d}.go"
                targets.append(f"{dir_rel}/{name}")
            elif seq % 2 == 0:
                name = f"half_f{seq:06d}.go"
            else:
                name = f"rest_f{seq:06d}.go"
            rel = f"{dir_rel}/{name}"
            if seq < shared_prefix_decl:
                decl = f"SearchSourceItem{seq:03d}"
                prefix_decls.append(rel)
            else:
                decl = f"Sym{seq:06d}"
            h.update(f"{rel}\x00{decl}\n".encode("utf-8"))
            seq += 1
    targets.sort()
    prefix_decls.sort()
    return ScaleTreeSpec(
        seed=seed,
        dirs=dirs,
        files_per_dir=files_per_dir,
        target_count=len(targets),
        shared_prefix_decl=len(prefix_decls),
        target_paths=tuple(targets),
        prefix_decl_paths=tuple(prefix_decls),
        fixture_sha256=h.hexdigest(),
    )


def cf07_indexed_search_commands() -> tuple[dict[str, str], ...]:
    """Reference portable command shapes extending CF07 G01/G04 parity checks."""
    return (
        {"id": "is01-rg-files-selective", "gate": "A01", "command": "rg --files -g '*crossbar_target*'"},
        {"id": "is01-rg-files-nul", "gate": "A01", "command": "rg --files -0 -g '*crossbar_target*'"},
        {"id": "is01-find-name-selective", "gate": "A02", "command": "find . -name '*crossbar_target*'"},
        {"id": "is01-find-type-f", "gate": "A02", "command": "find . -type f -name '*crossbar_target*'"},
        {"id": "is01-pipe-rg-fzf", "gate": "A05", "command": "rg --files -0 | fzf --read0 -f 'crsbr'"},
        {"id": "is01-readtags-project", "gate": "A07", "command": "readtags --project-tags -p -ne - SearchSource"},
    )
