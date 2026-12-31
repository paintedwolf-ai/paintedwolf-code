"""When a Go test skips: its skip sites and those of the functions it calls, as expressions over the
facts a lane fixes (GOOS, GOARCH, -short, the environment) and judged in three values."""

import os
import re

from ci_policy.tier_reach.source import parse_file, test_kind
from ci_policy.tier_reach.expression import MAX_DEPTH, Expression
from ci_policy.tier_reach.walk import Walker

REEXEC = re.compile(r"""-test\.run(?:=|\s|"\s*,\s*")['"]?\^?(\w+)""")
ASSIGNED = re.compile(r"([A-Za-z_]\w*)=")


class Index:
    """Every Go file of one module, by directory and package, with the skip clauses of each function."""

    def __init__(self, module_root, module_path):
        self.root = module_root
        self.module = module_path
        self.packages = {}
        self.importable = {}
        self.named_memo = {}
        self.files = []
        self.clauses_memo = {}
        self.subtests_memo = {}
        self._may_skip = None
        self.reexecuted_memo = {}
        self.child_environment_memo = {}
        for directory, names, files in os.walk(module_root):
            relative = os.path.relpath(directory, module_root)
            names[:] = sorted(n for n in names if n != "testdata" and not n.startswith((".", "_"))
                              and not os.path.exists(os.path.join(directory, n, "go.mod")))
            for name in sorted(files):
                if name.endswith(".go"):
                    parsed = parse_file(module_root / relative / name, "." if relative == "." else relative)
                    self.files.append(parsed)
                    self.packages.setdefault((parsed.directory, parsed.package), []).append(parsed)
                    if not parsed.package.endswith("_test"):
                        self.importable.setdefault(parsed.directory, []).append(parsed)

    def may_skip(self):
        """Names of functions that can reach a skip, by name alone; a superset that spares tokenizing the rest."""
        if self._may_skip is None:
            names = {f.name for file in self.files for f in file.functions if f.skips}
            while True:
                grown = names | {f.name for file in self.files for f in file.functions
                                 if f.name not in names and f.calls & names}
                if grown == names:
                    break
                names = grown
            self._may_skip = names
        return self._may_skip

    def reexecuted(self, directory):
        """Tests a package's own tests start as helper processes (`-test.run=^TestX$`): fixtures of the test
        that starts them, reached with it whatever their own gates say."""
        if directory not in self.reexecuted_memo:
            files = [f for (d, _), group in self.packages.items() if d == directory for f in group]
            texts = [f.text for file in files for f in file.functions]
            texts += [value for file in files for value in file.constants.values()]
            self.reexecuted_memo[directory] = {name for text in texts for name in REEXEC.findall(text)}
        return self.reexecuted_memo[directory]

    def child_environment(self, directory):
        """Variables a package's functions name beside `-test.run`: they set them for the test process they start."""
        if directory not in self.child_environment_memo:
            self.child_environment_memo[directory] = {
                name for (d, _), group in self.packages.items() if d == directory
                for file in group for function in file.functions if "-test.run" in function.text
                for name in self.assigned_variables(file, function.body)}
        return self.child_environment_memo[directory]

    def assigned_variables(self, file, body):
        """The names in `"NAME=value"`, and in `name+"="` when name is a constant."""
        for index, token in enumerate(body):
            if token.kind != "string":
                continue
            if match := ASSIGNED.match(token.value):
                yield match.group(1)
            elif token.value.startswith("=") and index > 1 and body[index - 1].text == "+":
                start = index - (4 if index > 3 and body[index - 3].text == "." else 2)
                name = Expression(self, file, {}).parse(body[start:index - 1])
                if name[0] == "str":
                    yield name[1]

    def tests(self):
        for file in self.files:
            for function in file.functions:
                kind = test_kind(function)
                if kind:
                    yield file, function

    def package_files(self, file):
        return self.packages.get((file.directory, file.package), [])

    def constant(self, file, name):
        for other in self.package_files(file):
            if name in other.constants:
                return other.constants[name]
        return None

    def import_directory(self, path):
        if path == self.module:
            return "."
        if path.startswith(self.module + "/"):
            return path[len(self.module) + 1:]
        return None

    def imported_files(self, file, alias):
        return self.importable.get(self.import_directory(file.imports.get(alias, "")), [])

    def named(self, files, name):
        """The functions and methods with one name in a package's files."""
        if not files:
            return []
        key = id(files)
        if key not in self.named_memo:
            functions = self.named_memo[key] = {}
            for file in files:
                for function in file.functions:
                    functions.setdefault(function.name, []).append(function)
        return self.named_memo[key].get(name, [])

    def definitions(self, file, qualifier, name):
        """Functions a call can reach: same-package names, imported module functions, and
        methods named once in the package."""
        if qualifier is None or qualifier in file.imports:
            files = self.package_files(file) if qualifier is None else self.imported_files(file, qualifier)
            return [f for f in self.named(files, name) if not f.receiver]
        methods = [f for f in self.named(self.package_files(file), name) if f.receiver]
        return methods if len({id(m.file) for m in methods}) == len(methods) else []

    def subtests(self, function):
        """The subtests a test starts with a function literal, and theirs, as far as they can skip."""
        for subtest, _ in self.subtest_chains(function):
            yield subtest

    def subtest_chains(self, function, ancestors=()):
        """Each subtest paired with its chain of enclosing subtests (outermost to innermost)."""
        self.clauses(function, test=True)
        for subtest in self.subtests_memo.get(id(function), []):
            chain = (*ancestors, subtest)
            yield subtest, chain
            yield from self.subtest_chains(subtest, chain)

    def clauses(self, function, depth=0, test=False):
        """Lists of conditions, each list a conjunction under which the function skips."""
        key = (id(function), test)
        if key in self.clauses_memo:
            return self.clauses_memo[key]
        self.clauses_memo[key] = []
        if not (test or function.skips or function.calls & self.may_skip()):
            return []
        result = []
        walker = Walker(function)
        try:
            sites = walker.walk()
        except (ValueError, IndexError) as error:
            raise ValueError(f"{function.file.path}:{function.line} {function.name}: {error}") from error
        self.subtests_memo[id(function)] = walker.subtests
        for site in sites:
            conditions = [(c, function.file) for c in site.conditions]
            if site.kind == "skip" or site.kind == "return" and test:
                result.append(conditions)
            elif site.kind == "call" and depth < MAX_DEPTH:
                for callee in self.definitions(function.file, site.qualifier, site.name):
                    for clause in self.clauses(callee, depth + 1):
                        result.append([*conditions, (("file", callee.file), None), *clause])
        self.clauses_memo[key] = result
        return result
