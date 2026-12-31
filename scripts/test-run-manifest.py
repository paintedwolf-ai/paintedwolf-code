#!/usr/bin/env python3
"""Persist and replay exact Go test runs."""

from __future__ import annotations

import argparse
import json
import os
import pathlib
import shutil
import subprocess
import sys
from datetime import datetime, timezone


_BASE_ENV_KEYS = (
    "CGO_ENABLED",
    "CI",
    "GOARCH",
    "GODEBUG",
    "GOEXPERIMENT",
    "GOFLAGS",
    "GOOS",
    "GOMAXPROCS",
    "GO_TEST_P",
    "GO_TEST_PARALLEL",
    "LANG",
    "LC_ALL",
    "LYCAON_BROWSER_BIN",
    "LYCAON_BROWSER_REQUIRED",
    "LYCAON_LLM_MOCK",
    "LYCAON_OPENGREP_CANDIDATE",
    "OPENGREP_STAGE_DIR",
    "PATH",
    "PW_GO_TEST_TIMEOUT_SECONDS",
    "TZ",
)

_PLAN_PATH = pathlib.Path(__file__).with_name("verification-plan.json")


def _plan_requirement_env() -> tuple[tuple[str, ...], tuple[str, ...]]:
    data = _read_json(str(_PLAN_PATH))
    environment = data.get("environment")
    if not isinstance(environment, dict):
        raise ValueError("verification-plan.json missing environment section")
    switches = environment.get("requirement_switches", [])
    tools = environment.get("requirement_tools", [])
    if not isinstance(switches, list) or not all(isinstance(k, str) and k for k in switches):
        raise ValueError("verification-plan.json requirement_switches must be a list of strings")
    if not isinstance(tools, list) or not all(isinstance(k, str) and k for k in tools):
        raise ValueError("verification-plan.json requirement_tools must be a list of strings")
    return tuple(switches), tuple(tools)


def _env_keys() -> tuple[str, ...]:
    switches, tools = _plan_requirement_env()
    return tuple(sorted(set(_BASE_ENV_KEYS) | set(switches) | set(tools)))


def _require_recorded_tools(replay_env: dict[str, str], tool_keys: tuple[str, ...]) -> None:
    for key in tool_keys:
        tool_path = replay_env.get(key)
        if not tool_path:
            continue
        if os.path.isabs(tool_path) or os.sep in tool_path or (os.altsep and os.altsep in tool_path):
            if not (os.path.isfile(tool_path) and os.access(tool_path, os.X_OK)):
                raise ValueError(f"recorded tool {key} is not executable: {tool_path}")
        elif shutil.which(tool_path, path=replay_env.get("PATH")) is None:
            raise ValueError(f"recorded tool {key} is no longer available: {tool_path}")


def _nul_items(path: str) -> list[str]:
    data = pathlib.Path(path).read_bytes()
    parts = data.split(b"\0")
    if parts and parts[-1] == b"":
        parts.pop()
    return [part.decode("utf-8") for part in parts]


def _read_json(path: str) -> dict:
    with open(path, encoding="utf-8") as handle:
        value = json.load(handle)
    if not isinstance(value, dict):
        raise ValueError("manifest root must be an object")
    return value


def _atomic_json(path: str, value: dict) -> None:
    destination = pathlib.Path(path)
    destination.parent.mkdir(parents=True, exist_ok=True)
    temporary = destination.with_name(f".{destination.name}.{os.getpid()}.tmp")
    temporary.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    os.replace(temporary, destination)


def _parse_overrides(values: list[str], allowed_keys: tuple[str, ...]) -> dict[str, str]:
    output: dict[str, str] = {}
    for value in values:
        key, separator, item = value.partition("=")
        if not separator or key not in allowed_keys:
            raise ValueError(f"invalid environment override: {value}")
        output[key] = item
    return output


def _rebase_path(value: str, source_root: str, current_source_root: str) -> str:
    prefix = source_root + os.sep
    parts = []
    for part in value.split(os.pathsep):
        if part == source_root:
            part = current_source_root
        elif part.startswith(prefix):
            part = current_source_root + part[len(source_root) :]
        parts.append(part)
    return os.pathsep.join(parts)


def create(args: argparse.Namespace) -> int:
    env_keys = _env_keys()
    environment: dict[str, str | None] = {key: os.environ.get(key) for key in env_keys}
    environment.update(_parse_overrides(args.env, env_keys))
    value = {
        "version": 1,
        "id": args.id,
        "name": args.name,
        "created_at": datetime.now(timezone.utc).isoformat(),
        "source_commit": args.source_commit,
        "source_ref": args.source_ref,
        "source_root": args.source_root,
        "runner_argv": _nul_items(args.runner_argv),
        "effective_go_argv": _nul_items(args.go_argv),
        "environment": environment,
        "failed_packages": [],
        "failed_tests": [],
        "failed_packages_without_tests": [],
    }
    _atomic_json(args.output, value)
    return 0


def finalize(args: argparse.Namespace) -> int:
    value = _read_json(args.manifest)
    packages = []
    path = pathlib.Path(args.failed_packages)
    if path.is_file():
        packages = [line.strip() for line in path.read_text(encoding="utf-8").splitlines() if line.strip()]
    value["failed_packages"] = sorted(set(packages))
    failed_tests: list[dict[str, str]] = []
    failed_packages_without_tests: list[str] = []
    if args.failed_tests:
        tests_path = pathlib.Path(args.failed_tests)
        if not tests_path.is_file():
            raise ValueError(f"missing failed-tests file: {tests_path}")
        details = _read_json(str(tests_path))
        if not isinstance(details, dict):
            raise ValueError(f"damaged failed-tests file {tests_path}: root must be an object")
        raw_tests = details.get("failed_tests")
        raw_pkg_only = details.get("failed_packages_without_tests")
        if not isinstance(raw_tests, list) or not isinstance(raw_pkg_only, list):
            raise ValueError(f"damaged failed-tests file {tests_path}: lists are required")
        for item in raw_tests:
            if (
                not isinstance(item, dict)
                or not isinstance(item.get("package"), str)
                or not isinstance(item.get("test"), str)
                or not item["package"]
                or not item["test"]
            ):
                raise ValueError(f"damaged failed-tests entry in {tests_path}")
            failed_tests.append({"package": item["package"], "test": item["test"]})
        for item in raw_pkg_only:
            if not isinstance(item, str) or not item:
                raise ValueError(f"damaged failed_packages_without_tests entry in {tests_path}")
            failed_packages_without_tests.append(item)
        failed_packages_without_tests = sorted(set(failed_packages_without_tests))
    value["failed_tests"] = failed_tests
    value["failed_packages_without_tests"] = failed_packages_without_tests
    _atomic_json(args.manifest, value)
    return 0


def replay(args: argparse.Namespace) -> int:
    value = _read_json(args.manifest)
    argv = value.get("runner_argv")
    environment = value.get("environment")
    source_root = value.get("source_root")
    if value.get("version") != 1 or not isinstance(argv, list) or not all(isinstance(v, str) for v in argv):
        raise ValueError("unsupported Go test manifest")
    if not isinstance(environment, dict):
        raise ValueError("manifest environment must be an object")
    if not isinstance(source_root, str) or not os.path.isabs(source_root):
        raise ValueError("manifest source root must be an absolute path")
    recorded_tests = value.get("failed_tests")
    recorded_pkg_only = value.get("failed_packages_without_tests")
    if not isinstance(recorded_tests, list) or not isinstance(recorded_pkg_only, list):
        raise ValueError("manifest is missing or has damaged failed_tests/failed_packages_without_tests lists")
    for item in recorded_tests:
        if (
            not isinstance(item, dict)
            or not isinstance(item.get("package"), str)
            or not isinstance(item.get("test"), str)
            or not item["package"]
            or not item["test"]
        ):
            raise ValueError("manifest contains a malformed failed_tests entry")
    for item in recorded_pkg_only:
        if not isinstance(item, str) or not item:
            raise ValueError("manifest contains a malformed failed_packages_without_tests entry")
    if not recorded_tests and not recorded_pkg_only:
        raise ValueError("manifest recorded no failures to replay")
    current_source_root = os.path.abspath(args.current_source_root)
    switches, tool_keys = _plan_requirement_env()
    env_keys = tuple(sorted(set(_BASE_ENV_KEYS) | set(switches) | set(tool_keys)))
    replay_env = os.environ.copy()
    for key in env_keys:
        item = environment.get(key)
        if item is None:
            replay_env.pop(key, None)
        elif isinstance(item, str):
            replay_env[key] = item
        else:
            raise ValueError(f"manifest environment value for {key} must be a string or null")
    if "PATH" in replay_env:
        replay_env["PATH"] = _rebase_path(replay_env["PATH"], source_root, current_source_root)
    for key in tool_keys:
        if key in replay_env and replay_env[key]:
            replay_env[key] = _rebase_path(replay_env[key], source_root, current_source_root)
    _require_recorded_tools(replay_env, tool_keys)
    replay_env["PW_TEST_REPLAY_MANIFEST"] = os.path.abspath(args.manifest)
    os.execvpe(args.runner, [args.runner, *argv], replay_env)
    return 1


def source_commit(args: argparse.Namespace) -> int:
    value = _read_json(args.manifest)
    commit = value.get("source_commit")
    if not isinstance(commit, str) or not commit:
        raise ValueError("manifest has no source commit")
    print(commit)
    return 0


def go_argv(args: argparse.Namespace) -> int:
    value = _read_json(args.manifest)
    argv = value.get("effective_go_argv")
    if value.get("version") != 1 or not isinstance(argv, list) or not all(isinstance(v, str) for v in argv):
        raise ValueError("manifest has no effective Go argument vector")
    sys.stdout.buffer.write(b"\0".join(item.encode("utf-8") for item in argv) + b"\0")
    return 0


def prune(args: argparse.Namespace) -> int:
    root = pathlib.Path(args.failures_root).resolve()
    root.mkdir(parents=True, exist_ok=True)
    runs = sorted(
        (path for path in root.iterdir() if path.is_dir() and path.name.startswith("go-test-")),
        key=lambda path: path.stat().st_mtime,
        reverse=True,
    )
    for path in runs[args.keep :]:
        manifest_path = path / "manifest.json"
        if manifest_path.is_file():
            ref = _read_json(str(manifest_path)).get("source_ref")
            if isinstance(ref, str) and ref.startswith("refs/painted-wolf/test-failures/"):
                subprocess.run(["git", "-C", args.repo, "update-ref", "-d", ref], check=False)
        shutil.rmtree(path)
    return 0


def parser() -> argparse.ArgumentParser:
    top = argparse.ArgumentParser()
    commands = top.add_subparsers(dest="command", required=True)

    create_parser = commands.add_parser("create")
    create_parser.add_argument("--output", required=True)
    create_parser.add_argument("--id", required=True)
    create_parser.add_argument("--name", required=True)
    create_parser.add_argument("--source-commit", required=True)
    create_parser.add_argument("--source-ref", required=True)
    create_parser.add_argument("--source-root", required=True)
    create_parser.add_argument("--runner-argv", required=True)
    create_parser.add_argument("--go-argv", required=True)
    create_parser.add_argument("--env", action="append", default=[])
    create_parser.set_defaults(func=create)

    finalize_parser = commands.add_parser("finalize")
    finalize_parser.add_argument("--manifest", required=True)
    finalize_parser.add_argument("--failed-packages", required=True)
    finalize_parser.add_argument("--failed-tests", default=None)
    finalize_parser.set_defaults(func=finalize)

    replay_parser = commands.add_parser("replay")
    replay_parser.add_argument("--manifest", required=True)
    replay_parser.add_argument("--runner", required=True)
    replay_parser.add_argument("--current-source-root", required=True)
    replay_parser.set_defaults(func=replay)

    source_parser = commands.add_parser("source-commit")
    source_parser.add_argument("--manifest", required=True)
    source_parser.set_defaults(func=source_commit)

    argv_parser = commands.add_parser("go-argv")
    argv_parser.add_argument("--manifest", required=True)
    argv_parser.set_defaults(func=go_argv)

    prune_parser = commands.add_parser("prune")
    prune_parser.add_argument("--failures-root", required=True)
    prune_parser.add_argument("--repo", required=True)
    prune_parser.add_argument("--keep", type=int, default=10)
    prune_parser.set_defaults(func=prune)
    return top


def main() -> int:
    args = parser().parse_args()
    try:
        return args.func(args)
    except (OSError, ValueError, json.JSONDecodeError) as error:
        print(f"test-run-manifest: {error}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
