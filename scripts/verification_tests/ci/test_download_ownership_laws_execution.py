"""Narrow structural download laws over the shared CI corpus.

Uses the shared CI workflow, composite action, and Taskfile corpus in
``verification_tests.ci.workflows`` with no heuristics, whole-file exemptions,
duplicated operation inventories, or independent filesystem walks. Replay,
cancellation, and publication behavior of individual downloaders is governed by
their real transfer suites.
"""
from __future__ import annotations

import ast
import unittest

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
SHELL_OWNER = "scripts/lib/download.sh"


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

    def test_ci_workflows_and_invoked_shell_scripts_forbid_wget(self):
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

        violations: list[str] = []

        def inspect_commands(source: str, parsed_commands: list[list[str]]) -> None:
            for argv in parsed_commands:
                if not argv:
                    continue
                program, _rest = invocation(argv)
                if program == "wget":
                    violations.append(f"{source} executes wget; use {SHELL_OWNER}")

        for source, parsed_commands in ci_entries:
            inspect_commands(source, parsed_commands)

        for rel in sorted(shell_scripts):
            inspect_commands(rel, commands((ROOT / rel).read_text(encoding="utf-8")))

        self.assertEqual(violations, [], "\n".join(violations))


if __name__ == "__main__":
    unittest.main()
