"""Release builds and the desktop rehearsal pass only the allowlisted environment to their children."""
import ast
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from linux_release.build_environment import ALLOWED, WITHHELD, allowlisted
import release_upgrade.host as host
from verification_tests.ci.workflows import credential_variables

SCRIPTS = Path(__file__).resolve().parents[2]
ENVIRONMENT = {"os.environ", "environ"}


def names(node, bound):
    """The strings an expression can hold when it is built from literals; None when it is not."""
    if isinstance(node, ast.Constant) and isinstance(node.value, str):
        return {node.value}
    if isinstance(node, ast.Name):
        return bound.get(node.id)
    if isinstance(node, (ast.Tuple, ast.List, ast.Set)):
        parts = [names(element, bound) for element in node.elts]
        return None if None in parts else set().union(*parts)
    if isinstance(node, ast.BinOp) and isinstance(node.op, ast.Add):
        left, right = names(node.left, bound), names(node.right, bound)
        return None if left is None or right is None else {first + second for first in left for second in right}
    return None


def literal_bindings(tree):
    """Each local name assigned, or iterated over, literal strings, with every value it takes."""
    bound = {}
    for _ in range(2):
        for node in ast.walk(tree):
            if isinstance(node, ast.Assign) and len(node.targets) == 1 and isinstance(node.targets[0], ast.Name):
                target, value = node.targets[0].id, node.value
            elif isinstance(node, (ast.comprehension, ast.For)) and isinstance(node.target, ast.Name):
                target, value = node.target.id, node.iter
            else:
                continue
            found = names(value, bound)
            if found is not None:
                bound.setdefault(target, set()).update(found)
    return bound


def environment_reads(tree):
    """Each expression a module uses to read its process environment, with the names it can hold."""
    bound = literal_bindings(tree)
    os_names = {"os"}
    env_names = set(ENVIRONMENT)
    getenv_names = {"os.getenv"}
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            for alias in node.names:
                if alias.name == "os":
                    local = alias.asname or alias.name
                    os_names.add(local)
                    env_names.add(f"{local}.environ")
                    getenv_names.add(f"{local}.getenv")
        elif isinstance(node, ast.ImportFrom) and node.level == 0 and node.module == "os":
            for alias in node.names:
                local = alias.asname or alias.name
                if alias.name == "environ":
                    env_names.add(local)
                elif alias.name == "getenv":
                    getenv_names.add(local)
    for node in ast.walk(tree):
        key = None
        if isinstance(node, ast.Call) and node.args:
            function = node.func
            if ast.unparse(function) in getenv_names or (
                    isinstance(function, ast.Attribute) and function.attr in {"get", "pop", "setdefault"}
                    and ast.unparse(function.value) in env_names):
                key = node.args[0]
        elif isinstance(node, ast.Subscript) and isinstance(node.ctx, ast.Load) \
                and ast.unparse(node.value) in env_names:
            key = node.slice
        elif isinstance(node, ast.Compare) and isinstance(node.ops[0], (ast.In, ast.NotIn)) \
                and ast.unparse(node.comparators[0]) in env_names:
            key = node.left
        if key is not None:
            yield ast.unparse(key), names(key, bound)


def module_file(name):
    base = SCRIPTS.joinpath(*name.split("."))
    return next((path for path in (base.with_suffix(".py"), base / "__init__.py") if path.is_file()), None)


def repository_imports(path, tree):
    """Repository modules a module imports, and repository scripts it names to run."""
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            yield from (module_file(alias.name) for alias in node.names)
        elif isinstance(node, ast.ImportFrom):
            if node.level:
                anchor = path.parents[node.level - 1].relative_to(SCRIPTS).parts
                base = ".".join(anchor + ((node.module,) if node.module else ()))
            else:
                base = node.module
            yield module_file(base)
            yield from (module_file(base + "." + alias.name) for alias in node.names)
        elif isinstance(node, ast.Constant) and isinstance(node.value, str) and node.value.endswith(".py") \
                and (SCRIPTS / node.value).is_file():
            yield SCRIPTS / node.value


def rehearsal_sources():
    """Every repository module reachable from the rehearsal's entry point, and the scripts they run."""
    pending, seen = [SCRIPTS / "release_upgrade/rehearse.py"], {}
    while pending:
        path = pending.pop()
        if path is not None and path not in seen:
            seen[path] = tree = ast.parse(path.read_text())
            pending.extend(repository_imports(path, tree))
    return seen


class BuildEnvironmentTests(unittest.TestCase):
    def test_no_credential_a_workflow_provides_is_allowlisted(self):
        credentials = credential_variables()
        self.assertTrue(credentials)
        for name in sorted(credentials):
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

    def test_every_variable_the_rehearsal_reads_is_declared(self):
        declared = ALLOWED | WITHHELD | credential_variables()
        sources = rehearsal_sources()
        self.assertTrue(sources)
        for path, tree in sources.items():
            for expression, possible in environment_reads(tree):
                with self.subTest(source=path.relative_to(SCRIPTS).as_posix(), read=expression):
                    self.assertIsNotNone(possible)
                    self.assertLessEqual(possible, declared)

    def test_environment_reads_catches_aliased_os_imports(self):
        sample = ast.parse(
            "import os as o\n"
            "from os import getenv as g, environ as e\n"
            "o.getenv('A')\n"
            "g('B')\n"
            "_ = e['C']\n"
            "_ = e.get('D')\n"
            "_ = 'E' in e\n"
            "_ = o.environ.pop('F', None)\n"
        )
        found = set().union(*(possible for _, possible in environment_reads(sample) if possible))
        self.assertEqual(found, {"A", "B", "C", "D", "E", "F"})

    def test_withheld_variables_never_reach_a_child(self):
        source = {name: "withheld" for name in WITHHELD} | {name: "allowed" for name in ALLOWED}
        self.assertEqual(allowlisted(source), {name: "allowed" for name in ALLOWED})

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
