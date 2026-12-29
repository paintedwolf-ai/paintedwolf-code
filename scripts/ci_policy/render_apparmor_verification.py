#!/usr/bin/env python3
"""Render CI AppArmor userns verification profiles from the shared template."""

from __future__ import annotations

import argparse
import os
from pathlib import Path
import re
import sys
from typing import Sequence

SCRIPTS = Path(__file__).resolve().parents[1]
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

from artifact_paths import run_root as resolve_run_root  # noqa: E402

TEMPLATE = Path(__file__).resolve().parents[2] / ".github/actions/setup-verification/apparmor-verification-userns"
PLACEHOLDER = "@RUN_ROOT@"
_PROFILE_NAME_RE = re.compile(r"^[a-z0-9][a-z0-9-]*$")
_FORBIDDEN_PATH_CHARS = frozenset('"\'\\*?[]{}^#@')
_ALLOWED_SUFFIX_RE = re.compile(r"^/[A-Za-z0-9._/*-]+$")


def validate_literal_path(value: str, label: str = "path") -> str:
    """Validate that value is an absolute literal path safe for AppArmor policy interpolation."""
    if not value or not value.startswith("/"):
        raise ValueError(f"{label} must be an absolute path: {value!r}")
    if any(ord(ch) < 32 or ord(ch) == 127 or ch.isspace() for ch in value):
        raise ValueError(f"{label} contains control or whitespace characters: {value!r}")
    if any(ch in _FORBIDDEN_PATH_CHARS for ch in value):
        raise ValueError(f"{label} contains unsupported AppArmor/glob syntax: {value!r}")
    if ".." in Path(value).parts:
        raise ValueError(f"{label} must not contain parent traversal segments: {value!r}")
    if len(value) > 1 and value.endswith("/"):
        raise ValueError(f"{label} must not end with a trailing slash: {value!r}")
    return value


def parse_sidecar(spec: str) -> tuple[str, str, str]:
    """Parse '<profile-name>=<literal-base>:<relative-suffix>' for a workflow-specific sidecar."""
    name, sep, rest = spec.partition("=")
    if not sep or not _PROFILE_NAME_RE.match(name):
        raise ValueError(f"invalid sidecar profile name: {spec!r}")
    base, colon, suffix = rest.partition(":")
    if not colon:
        raise ValueError(f"sidecar must have '<name>=<base>:<suffix>' form: {spec!r}")
    validated_base = validate_literal_path(base, f"sidecar {name} base")
    if not _ALLOWED_SUFFIX_RE.match(suffix) or ".." in suffix.split("/"):
        raise ValueError(f"invalid sidecar suffix for {name}: {suffix!r}")
    return name, validated_base, suffix


def render_shared(run_root_path: str | Path, template_path: Path = TEMPLATE) -> str:
    """Render the shared AppArmor verification profile declarations for run_root_path."""
    validated_root = validate_literal_path(str(run_root_path), "run_root")
    template = template_path.read_text(encoding="utf-8")
    if PLACEHOLDER not in template:
        raise ValueError(f"AppArmor template {template_path} is missing {PLACEHOLDER}")
    return template.replace(PLACEHOLDER, validated_root)


def _render_sidecar_blocks(sidecars: Sequence[tuple[str, str, str]]) -> list[str]:
    blocks = []
    for name, base, suffix in sidecars:
        if not _PROFILE_NAME_RE.match(name):
            raise ValueError(f"invalid sidecar profile name: {name!r}")
        validated_base = validate_literal_path(base, f"sidecar {name} base")
        if not _ALLOWED_SUFFIX_RE.match(suffix) or ".." in suffix.split("/"):
            raise ValueError(f"invalid sidecar suffix for {name}: {suffix!r}")
        blocks.append(
            f'profile {name} "{validated_base}{suffix}" flags=(unconfined) {{\n  userns,\n}}'
        )
    return blocks


def render_sidecars(sidecars: Sequence[tuple[str, str, str]]) -> str:
    """Render standalone workflow-specific sidecar profiles without shared verification grants."""
    if not sidecars:
        raise ValueError("at least one sidecar profile is required")
    header = "abi <abi/4.0>,\n\ninclude <tunables/global>"
    return "\n\n".join([header, *_render_sidecar_blocks(sidecars)]) + "\n"


def render_profile(
    run_root_path: str | Path,
    sidecars: Sequence[tuple[str, str, str]] = (),
    template_path: Path = TEMPLATE,
) -> str:
    """Render shared declarations plus distinct workflow-specific sidecar profiles."""
    blocks = [render_shared(run_root_path, template_path).rstrip("\n"), *_render_sidecar_blocks(sidecars)]
    return "\n\n".join(blocks) + "\n"


def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Render CI AppArmor verification profiles.")
    parser.add_argument("--run-root", help="Resolved verification run root (defaults to artifact_paths.run_root).")
    parser.add_argument("--template", type=Path, default=TEMPLATE, help="Path to the shared profile template.")
    parser.add_argument(
        "--sidecars-only",
        action="store_true",
        help="Render only the requested --sidecar profiles without shared verification grants.",
    )
    parser.add_argument(
        "--sidecar",
        action="append",
        default=[],
        help="Workflow-specific sidecar in '<name>=<literal-base>:<suffix>' form.",
    )
    args = parser.parse_args(argv)
    sidecars = [parse_sidecar(spec) for spec in args.sidecar]
    if args.sidecars_only:
        sys.stdout.write(render_sidecars(sidecars))
        return 0
    target_root = args.run_root if args.run_root is not None else str(resolve_run_root(os.environ))
    sys.stdout.write(render_profile(target_root, sidecars=sidecars, template_path=args.template))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
