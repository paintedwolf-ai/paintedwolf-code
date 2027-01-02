"""Shared Git environment sanitizer for isolated benchmark fixture repositories."""

from __future__ import annotations

import os
import pathlib
import subprocess

GIT_CALLER_ENV_VARS: tuple[str, ...] = (
    "GIT_DIR",
    "GIT_INDEX_FILE",
    "GIT_WORK_TREE",
    "GIT_PREFIX",
    "GIT_OBJECT_DIRECTORY",
    "GIT_ALTERNATE_OBJECT_DIRECTORIES",
    "GIT_COMMON_DIR",
    "GIT_CONFIG_GLOBAL",
    "GIT_CONFIG_SYSTEM",
    "GIT_CONFIG_PARAMETERS",
    "GIT_CONFIG_COUNT",
)


def fixture_git(
    root: str | pathlib.Path,
    *args: str,
    name: str = "WEA Fixture",
    email: str = "fixture@example.invalid",
) -> str:
    """Run Git in a fixture repository as the fixture's own author, without the caller's Git configuration."""
    env = dict(os.environ)
    for key in GIT_CALLER_ENV_VARS:
        env.pop(key, None)
    env["GIT_CONFIG_NOSYSTEM"] = "1"
    env["GIT_CONFIG_GLOBAL"] = os.devnull
    settings = (f"user.name={name}", f"user.email={email}", "commit.gpgsign=false", f"core.hooksPath={os.devnull}")
    command = ["git", *(part for setting in settings for part in ("-c", setting)), *args]
    return subprocess.run(command, cwd=str(root), env=env, check=True, capture_output=True, text=True).stdout.strip()


def init_git_fixture_repo(
    project_dir: str | pathlib.Path,
    *,
    message: str = "initial fixture",
    name: str = "WEA Fixture",
    email: str = "fixture@example.invalid",
    skip_if_initialized: bool = False,
) -> None:
    """Initialize and commit a standalone fixture repository without inheriting caller Git env."""
    root = pathlib.Path(project_dir)
    root.mkdir(parents=True, exist_ok=True)
    if skip_if_initialized and (root / ".git").exists():
        return
    for args in (("init", "-q"), ("add", "."), ("commit", "-qm", message)):
        fixture_git(root, *args, name=name, email=email)
