"""Structural ownership laws for shared Python and shell download entrypoints.

Uses the shared CI workflow, composite action, and Taskfile corpus in
``verification_tests.ci.workflows`` with no duplicated operation inventories or
independent filesystem walks. Replay, cancellation, and publication behavior of
individual downloaders is governed by their real transfer suites.
"""
from __future__ import annotations

import ast
import unittest

from ci_policy import download as python_download_owner
from verification_tests.ci.workflows import (
    ROOT,
    action,
    actions,
    commands,
    invocation,
    taskfile,
    workflows,
)

PYTHON_OWNER = "scripts/ci_policy/download.py"
PYTHON_OWNER_CALLABLES = ("download_file", "fetch_bytes", "stream_digest")
SHELL_OWNER = "scripts/lib/download.sh"

# Live exemptions for non-download curl -o/--output calls in CI-invoked shell scripts.
SHELL_FILE_DOWNLOAD_EXEMPTIONS: dict[str, str] = {
    "scripts/release-r2-live-test.sh": (
        "live R2 CDN propagation convergence poll loop comparing bytes with cache-busting query string"
    ),
    "scripts/release-r2-publish-pointer.sh": (
        "live R2 CDN propagation convergence poll comparing published pointer and .sig against local files"
    ),
    "scripts/upgrade-corpus-seed.sh": (
        "local localhost engine /v1/backup export call with bearer auth"
    ),
}


def _ci_shell_commands() -> list[tuple[str, list[list[str]]]]:
    """Collect parsed shell commands from workflows, composite actions, and Taskfile."""
    entries: list[tuple[str, list[list[str]]]] = []
    for spec in workflows():
        for job in spec.jobs.values():
            for step in job.steps:
                if step.run:
                    entries.append((spec.path, step.commands()))
    for name in actions():
        action_path = f".github/actions/{name}/action.yml"
        for step in action(name):
            if step.run:
                entries.append((action_path, step.commands()))
    for task_name, task in taskfile().items():
        for cmd in task.get("cmds") or ():
            raw = cmd if isinstance(cmd, str) else (cmd.get("cmd") if isinstance(cmd, dict) else None)
            if isinstance(raw, str):
                text = raw.replace("{{.SCRIPTS_DIR}}", "scripts")
                entries.append((f"Taskfile.yml:{task_name}", commands(text)))
    return entries


def _resolve_repo_script(program: str, suffix: str) -> str | None:
    cleaned = program.strip("'\"")
    if not cleaned.endswith(suffix):
        return None
    marker = "scripts/"
    idx = cleaned.find(marker)
    if idx < 0:
        return None
    rel = cleaned[idx:]
    return rel if (ROOT / rel).is_file() else None


def _executes_download_sh(argv: list[str]) -> bool:
    """True only when argv actually executes or sources scripts/lib/download.sh."""
    if not argv:
        return False
    program, rest = invocation(argv)
    if program in ("source", ".") and rest:
        program = rest[0]
    cleaned = program.strip("'\"")
    return (
        cleaned == SHELL_OWNER
        or cleaned.endswith("/scripts/lib/download.sh")
        or cleaned.endswith("/lib/download.sh")
    )


def _is_curl_file_download(argv: list[str]) -> bool:
    """Distinguish curl file downloads from health checks, API writes, and status/header probes."""
    program, args = invocation(argv)
    if program != "curl":
        return False
    has_file_output = False
    is_probe_or_mutation = False
    index = 0
    while index < len(args):
        token = args[index]
        if token in ("-o", "--output") and index + 1 < len(args):
            if args[index + 1] != "/dev/null":
                has_file_output = True
            index += 2
            continue
        if token.startswith("--output=") and token.split("=", 1)[1] != "/dev/null":
            has_file_output = True
        elif token in ("-O", "--remote-name", "--remote-name-all"):
            has_file_output = True
        elif token in ("-w", "--write-out", "-D", "--dump-header") or token.startswith(
            ("--write-out=", "--dump-header=")
        ):
            is_probe_or_mutation = True
        elif token in ("-X", "--request") and index + 1 < len(args):
            if args[index + 1].upper() in ("POST", "PUT", "DELETE", "PATCH"):
                is_probe_or_mutation = True
            index += 2
            continue
        index += 1
    return has_file_output and not is_probe_or_mutation


def _has_urlretrieve_call(tree: ast.AST) -> list[int]:
    direct: set[str] = set()
    req_aliases: set[str] = set()
    root_aliases: set[str] = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            for alias in node.names:
                bound = alias.asname or alias.name
                if alias.name == "urllib.request":
                    req_aliases.add(bound)
                    if alias.asname is None:
                        root_aliases.add("urllib")
                elif alias.name == "urllib":
                    root_aliases.add(bound)
        elif isinstance(node, ast.ImportFrom):
            if node.module == "urllib.request":
                for alias in node.names:
                    if alias.name == "urlretrieve":
                        direct.add(alias.asname or alias.name)
            elif node.module == "urllib":
                for alias in node.names:
                    if alias.name == "request":
                        req_aliases.add(alias.asname or alias.name)

    lines: list[int] = []
    for node in ast.walk(tree):
        if not isinstance(node, ast.Call):
            continue
        func = node.func
        if isinstance(func, ast.Name) and func.id in direct:
            lines.append(node.lineno)
        elif isinstance(func, ast.Attribute) and func.attr == "urlretrieve":
            owner = func.value
            if isinstance(owner, ast.Name) and owner.id in req_aliases:
                lines.append(node.lineno)
            elif (
                isinstance(owner, ast.Attribute)
                and owner.attr == "request"
                and isinstance(owner.value, ast.Name)
                and owner.value.id in root_aliases
            ):
                lines.append(node.lineno)
    return lines


class DownloadOwnershipLaws(unittest.TestCase):
    def test_python_download_owner_anchors_exist(self):
        owner_path = ROOT / PYTHON_OWNER
        self.assertTrue(owner_path.is_file(), f"missing Python download owner {PYTHON_OWNER}")
        for name in PYTHON_OWNER_CALLABLES:
            attr = getattr(python_download_owner, name, None)
            self.assertTrue(callable(attr), f"{PYTHON_OWNER} missing callable {name}")
        self.assertTrue(python_download_owner.RETRYABLE_HTTP_STATUS)
        self.assertTrue(python_download_owner.DEFAULT_USER_AGENT)

    def test_ci_invoked_python_scripts_forbid_legacy_urlretrieve(self):
        ci_python_scripts: set[str] = set()
        for _source, parsed_commands in _ci_shell_commands():
            for argv in parsed_commands:
                program, _rest = invocation(argv)
                rel = _resolve_repo_script(program, ".py")
                if rel is not None and rel != PYTHON_OWNER:
                    ci_python_scripts.add(rel)

        self.assertGreater(len(ci_python_scripts), 0, "expected CI-invoked Python scripts")
        violations: list[str] = []
        for rel in sorted(ci_python_scripts):
            tree = ast.parse((ROOT / rel).read_text(encoding="utf-8"), filename=rel)
            for lineno in _has_urlretrieve_call(tree):
                violations.append(
                    f"{rel}:{lineno} calls urllib.request.urlretrieve; use ci_policy.download"
                )
        self.assertEqual(violations, [], "\n".join(violations))

    def test_ci_workflows_and_invoked_shell_scripts_route_file_downloads_through_download_sh(self):
        owner_path = ROOT / SHELL_OWNER
        self.assertTrue(owner_path.is_file(), f"missing shell download owner {SHELL_OWNER}")

        ci_entries = _ci_shell_commands()
        self.assertTrue(ci_entries, "expected parsed CI workflow, action, and Taskfile commands")

        shell_scripts: set[str] = set()
        for _source, parsed_commands in ci_entries:
            for argv in parsed_commands:
                program, _rest = invocation(argv)
                rel = _resolve_repo_script(program, ".sh")
                if rel is not None and rel != SHELL_OWNER:
                    shell_scripts.add(rel)
        self.assertGreater(len(shell_scripts), 0, "expected CI-invoked shell scripts")

        executors: set[str] = set()
        violations: list[str] = []
        matched_exemptions: set[str] = set()

        def inspect_commands(source: str, parsed_commands: list[list[str]]) -> None:
            for argv in parsed_commands:
                if not argv:
                    continue
                if _executes_download_sh(argv):
                    executors.add(source)
                program, _rest = invocation(argv)
                if program == "wget":
                    violations.append(f"{source} executes wget; use {SHELL_OWNER}")
                elif _is_curl_file_download(argv):
                    if source in SHELL_FILE_DOWNLOAD_EXEMPTIONS:
                        matched_exemptions.add(source)
                    else:
                        violations.append(
                            f"{source} executes curl file download ({' '.join(argv[:6])} ...); use {SHELL_OWNER}"
                        )

        for source, parsed_commands in ci_entries:
            inspect_commands(source, parsed_commands)

        for rel in sorted(shell_scripts):
            inspect_commands(rel, commands((ROOT / rel).read_text(encoding="utf-8")))

        self.assertGreater(len(executors), 0, f"expected nonempty {SHELL_OWNER} execution selection")
        self.assertEqual(violations, [], "\n".join(violations))
        stale = sorted(set(SHELL_FILE_DOWNLOAD_EXEMPTIONS) - matched_exemptions)
        self.assertEqual(stale, [], f"stale shell download exemptions: {stale}")


if __name__ == "__main__":
    unittest.main()
