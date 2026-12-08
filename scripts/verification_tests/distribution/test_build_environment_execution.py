"""Release builds and the desktop rehearsal pass only the allowlisted environment to their children."""
import ast
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from linux_release.build_environment import ALLOWED, allowlisted
import release_upgrade.host as host
from verification_tests.ci.workflows import credential_variables

SCRIPTS = Path(__file__).resolve().parents[2]
ENVIRONMENT = {"os.environ", "environ"}


def environment_reads(tree):
    """Variable names a module reads from its process environment by constant name."""
    for node in ast.walk(tree):
        if isinstance(node, ast.Call) and node.args and isinstance(node.args[0], ast.Constant):
            function = node.func
            if ast.unparse(function) == "os.getenv" or (
                    isinstance(function, ast.Attribute) and function.attr in {"get", "pop", "setdefault"}
                    and ast.unparse(function.value) in ENVIRONMENT):
                yield node.args[0].value
        elif isinstance(node, ast.Subscript) and ast.unparse(node.value) in ENVIRONMENT \
                and isinstance(node.slice, ast.Constant):
            yield node.slice.value
        elif isinstance(node, ast.Compare) and isinstance(node.ops[0], (ast.In, ast.NotIn)) \
                and ast.unparse(node.comparators[0]) in ENVIRONMENT and isinstance(node.left, ast.Constant):
            yield node.left.value


def rehearsal_sources():
    """The rehearsal's modules (its package imports from its entry point) and the scripts they run."""
    pending, seen = [SCRIPTS / "release_upgrade/rehearse.py"], {}
    while pending:
        path = pending.pop()
        if path in seen:
            continue
        seen[path] = tree = ast.parse(path.read_text())
        for node in ast.walk(tree):
            if isinstance(node, ast.ImportFrom) and (node.module or "").startswith("release_upgrade."):
                pending.append(SCRIPTS / (node.module.replace(".", "/") + ".py"))
            elif isinstance(node, ast.Constant) and isinstance(node.value, str) and node.value.endswith(".py") \
                    and (SCRIPTS / node.value).is_file():
                pending.append(SCRIPTS / node.value)
    return seen


class BuildEnvironmentTests(unittest.TestCase):
    def test_no_credential_a_workflow_provides_is_allowlisted(self):
        for name in sorted(credential_variables()):
            with self.subTest(name=name):
                self.assertNotIn(name, ALLOWED)

    def test_a_variable_passes_exactly_when_it_is_allowlisted(self):
        source = {name: "allowed" for name in ALLOWED} | {name: "credential" for name in credential_variables()}
        result = allowlisted(source)
        for name in sorted(source):
            with self.subTest(name=name):
                self.assertEqual(name in result, name in ALLOWED)
                if name in result:
                    self.assertEqual(result[name], source[name])

    def test_every_variable_the_rehearsal_reads_is_allowlisted_or_a_declared_credential(self):
        credentials = credential_variables()
        sources = rehearsal_sources()
        for path, tree in sources.items():
            for name in environment_reads(tree):
                with self.subTest(source=path.name, variable=name):
                    self.assertTrue(name in ALLOWED or name in credentials)

    def test_an_admitted_rehearsal_host_keeps_only_allowlisted_variables(self):
        with tempfile.TemporaryDirectory() as home:
            runner = {"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted",
                      "HOME": home, "PATH": os.environ["PATH"]}
            provided = {**runner, **{name: "credential" for name in credential_variables()}}
            with patch.object(host.platform, "system", return_value="Darwin"), \
                    patch.object(host.platform, "machine", return_value="arm64"), \
                    patch("pwd.getpwuid", return_value=SimpleNamespace(pw_dir=home)), \
                    patch.dict(host.os.environ, provided, clear=True):
                self.assertEqual(host.require_disposable_host(), Path(home).resolve() / ".config/paintedwolf")
                self.assertEqual(dict(host.os.environ), allowlisted(provided))


if __name__ == "__main__":
    unittest.main()
