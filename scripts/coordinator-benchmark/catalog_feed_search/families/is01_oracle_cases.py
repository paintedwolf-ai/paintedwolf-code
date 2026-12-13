"""IS01 indexed-command-search oracle corpus and CF06/CF07 reference case definitions.

Uses the exact same SHA-256(seed:dir) ordering, exact-half `half_` naming, and
full-content SHA-256 digest as Go `programtest.GenerateScaleCorpus`.
"""

from __future__ import annotations

from dataclasses import dataclass
import hashlib
import json
import sys


IS01_SCALE_SEED = 701


@dataclass(frozen=True)
class ScaleTreeSpec:
    seed: int
    dirs: int
    files_per_dir: int
    target_count: int
    shared_prefix_decl: int
    half_match_count: int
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
    """Return the canonical seed-701 scale tree layout shared by Go and CF06/CF07."""
    ranks = sorted(
        range(dirs),
        key=lambda d: (hashlib.sha256(f"{seed}:{d:04d}".encode("utf-8")).digest(), d),
    )
    target_dirs = {d: idx for idx, d in enumerate(ranks[:target_count])}
    half_per_dir = files_per_dir // 2

    h = hashlib.sha256()
    targets: list[str] = []
    prefix_decls: list[str] = []
    half_count = 0
    seq = 0
    for d in range(dirs):
        dir_rel = f"d{d:04d}"
        t_idx = target_dirs.get(d)
        for f in range(files_per_dir):
            if t_idx is not None:
                if f == 0:
                    name = f"crossbar_target_{t_idx:02d}.go"
                elif f <= half_per_dir:
                    name = f"half_f{seq:06d}.go"
                    half_count += 1
                else:
                    name = f"rest_f{seq:06d}.go"
            elif f < half_per_dir:
                name = f"half_f{seq:06d}.go"
                half_count += 1
            else:
                name = f"rest_f{seq:06d}.go"
            rel = f"{dir_rel}/{name}"
            if seq < shared_prefix_decl:
                decl = f"SearchSourceItem{seq:03d}"
                prefix_decls.append(rel)
            else:
                decl = f"Sym{seq:06d}"
            body = f"package {dir_rel}\n\nfunc {decl}() int {{ return {seq} }}\n"
            if t_idx is not None and f == 0:
                body += "// xqztarget marker\n"
                targets.append(rel)
            h.update(f"{rel}\x00{body}\x00".encode("utf-8"))
            seq += 1
    targets.sort()
    prefix_decls.sort()
    return ScaleTreeSpec(
        seed=seed,
        dirs=dirs,
        files_per_dir=files_per_dir,
        target_count=len(targets),
        shared_prefix_decl=len(prefix_decls),
        half_match_count=half_count,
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


def main(argv: list[str] | None = None) -> dict[str, object]:
    args = sys.argv[1:] if argv is None else argv
    dirs = int(args[0]) if len(args) > 0 else 10
    files_per_dir = int(args[1]) if len(args) > 1 else 10
    targets = int(args[2]) if len(args) > 2 else 5
    shared = int(args[3]) if len(args) > 3 else 25
    spec = build_scale_tree_spec(
        dirs=dirs, files_per_dir=files_per_dir, target_count=targets, shared_prefix_decl=shared
    )
    payload: dict[str, object] = {
        "seed": spec.seed,
        "dirs": spec.dirs,
        "files": spec.dirs * spec.files_per_dir,
        "half_match_count": spec.half_match_count,
        "target_paths": list(spec.target_paths),
        "prefix_decl_paths": list(spec.prefix_decl_paths),
        "fixture_sha256": spec.fixture_sha256,
    }
    print(json.dumps(payload))
    return payload


if __name__ == "__main__":
    main()
