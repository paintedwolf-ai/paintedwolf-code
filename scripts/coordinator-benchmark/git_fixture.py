"""Shared Git environment isolation for benchmark repositories and fixtures."""

from __future__ import annotations

import functools
import os
import pathlib
import subprocess
from typing import Mapping


@functools.lru_cache(maxsize=1)
def local_git_env_vars() -> tuple[str, ...]:
    """Ask Git itself for every repository-binding environment variable."""
    result = subprocess.run(
        ["git", "rev-parse", "--local-env-vars"],
        capture_output=True,
        text=True,
        check=True,
    )
    return tuple(line.strip() for line in result.stdout.splitlines() if line.strip())


def repo_git_env(base_env: Mapping[str, str] | None = None) -> dict[str, str]:
    """Return an environment with repository-binding Git variables stripped.

    Use this when invoking Git against another real repository so caller
    GIT_DIR/GIT_WORK_TREE/GIT_INDEX_FILE/etc. cannot hijack the target, while
    leaving user/system Git configuration intact.
    """
    env = dict(os.environ if base_env is None else base_env)
    for key in local_git_env_vars():
        env.pop(key, None)
    return env


def fixture_git_env(base_env: Mapping[str, str] | None = None) -> dict[str, str]:
    """Return a fully isolated Git environment for synthetic fixture repositories.

    Drops every variable from `git rev-parse --local-env-vars` and explicitly
    disables global/system Git config and interactive prompts (matching
    `lycaon/internal/gitexec/env.go` `queryEnv`).
    """
    env = repo_git_env(base_env)
    env["GIT_CONFIG_GLOBAL"] = os.devnull
    env["GIT_CONFIG_SYSTEM"] = os.devnull
    env["GIT_CONFIG_NOSYSTEM"] = "1"
    env["GIT_TERMINAL_PROMPT"] = "0"
    env["GIT_PAGER"] = "cat"
    return env


def clean_git_env(base_env: Mapping[str, str] | None = None) -> dict[str, str]:
    """Backward-compatible alias for fixture_git_env."""
    return fixture_git_env(base_env)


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
    env = fixture_git_env()
    for cmd in (
        ["git", "init", "-q"],
        ["git", "add", "."],
        ["git", "-c", f"user.name={name}", "-c", f"user.email={email}", "commit", "-qm", message],
    ):
        subprocess.run(cmd, cwd=str(root), env=env, check=True)
