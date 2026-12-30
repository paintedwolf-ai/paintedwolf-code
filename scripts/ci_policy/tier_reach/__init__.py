"""Every Go test runs in a scheduled tier, or the declared not-run set names it.

A tier's runs come from the catalog's CI lanes and from `./task` steps of the workflows events start
(and Qualification). A test is reached when one run builds its file (GOOS, GOARCH, tags), selects its
package and name, and no skip site of the test or of a function it calls is certain to be taken under
that run's -short mode and the environment the scheduler passes on. The same holds for each subtest a
test starts with a function literal. A named test list declares exactly the packages that define its tests."""

import re
import sys

from ci_policy.tier_reach.conditions import Index
from ci_policy.tier_reach.expression import Expression, evaluate
from ci_policy.tier_reach.runs import GO_MODULE, ROOT, WORKFLOWS, lane_runs, workflow_runs
from verification_plan import catalog, module_path


class Reach:
    def __init__(self, index, runs):
        self.index = index
        self.runs = runs
        self.compiled = {}

    def condition(self, condition, file, run):
        if isinstance(condition, tuple):
            return condition[1].builds(run.goos, run.goarch, run.tags)
        key = id(condition)
        if key not in self.compiled:
            tree = Expression(self.index, file, condition.bindings).parse(condition.tokens)
            self.compiled[key] = ("not", tree) if condition.negated else tree
        return evaluate(self.compiled[key], run)

    def skipped(self, clauses, run):
        """The first clause certain to skip under run, or None."""
        for clause in clauses:
            if all(self.condition(c, f, run) is True for c, f in clause):
                return clause
        return None

    def judge(self, file, function):
        """None when some run reaches the test, else the furthest gate it passed."""
        runs = [r for r in self.runs if r.selects_package(file.directory)]
        if not runs:
            return "no run selects its package"
        runs = [r for r in runs if file.builds(r.goos, r.goarch, r.tags)]
        if not runs:
            return f"no run builds it ({file.path.name}: {file.build or 'file name'})"
        if function.name in self.index.reexecuted(file.directory):
            return None
        runs = [r for r in runs if r.selects_name(function.name)]
        if not runs:
            return "no run's -run selects it"
        clause = self.always_skipped(function, runs)
        return None if clause is None else f"every run that builds it skips it ({describe(clause)})"

    def always_skipped(self, function, runs):
        """The clause that skips the function in the last run, when every run skips it."""
        clauses = self.index.clauses(function, test=True)
        taken = [self.skipped(clauses, run) for run in runs]
        return None if None in taken else taken[-1]

    def subtest_skipped(self, chain, run):
        """The first clause certain to skip any subtest in chain (outermost to innermost) under run, or None."""
        for subtest in chain:
            for condition in subtest.conditions:
                if self.condition(condition, subtest.file, run) is False:
                    negated = type(condition)(condition.tokens, not condition.negated, condition.bindings)
                    return [(negated, subtest.file)]
            clause = self.skipped(self.index.clauses(subtest, test=True), run)
            if clause is not None:
                return clause
        return None

    def skipped_subtests(self, file, function):
        """The subtests that skip in every run that reaches their test, each with its reason."""
        clauses = self.index.clauses(function, test=True)
        runs = [r for r in self.runs if r.selects_package(file.directory) and file.builds(r.goos, r.goarch, r.tags)
                and r.selects_name(function.name) and self.skipped(clauses, r) is None]
        for subtest, chain in self.index.subtest_chains(function):
            sub_runs = [r for r in runs if r.selects_name(subtest.name, subtest.parts)]
            if not sub_runs:
                yield subtest.name, "no run's -run selects it"
                continue
            taken = [self.subtest_skipped(chain, run) for run in sub_runs]
            if None not in taken:
                yield subtest.name, f"every run that reaches its test skips it ({describe(taken[-1])})"


def describe(clause):
    """The written conditions of a skip clause, innermost last."""
    written = []
    for condition, _ in clause:
        if isinstance(condition, tuple):
            continue
        text = " ".join(t.text for t in condition.tokens)
        written.append(f"!({text})" if condition.negated else text)
    return " && ".join(written) or "unconditional"


def load_workflows():
    from toolchain import python_tools
    sys.path.insert(0, str(python_tools.provision(ROOT / "scripts" / "workflow_lint" / "requirements.txt")))
    import yaml
    return {path.name: yaml.safe_load(path.read_text()) for path in sorted(WORKFLOWS.glob("*.yml"))}


def not_run():
    """The declared not-run set: whole build tags, and Go and Rust tests named by path and function."""
    declaration = catalog()["not_run"]
    groups = declaration["tests"]
    return (declaration["tags"], {name for group in groups for name in group.get("go", [])},
            {name for group in groups for name in group.get("rust", [])})


def unreached(index, runs, tags, named):
    reach = Reach(index, runs)
    findings, matched = [], set()
    for file, function in index.tests():
        key = f"{file.directory}/{file.path.name}:{function.name}"
        reason = reach.judge(file, function)
        exempt = key in named or (file.build is not None
                                  and any(re.search(rf"(?<![!\w]){re.escape(t)}\b", file.build) for t in tags))
        if exempt:
            matched.add(key)
        if reason and not exempt:
            findings.append(f"{key}: {reason}")
        elif not reason and key in named:
            findings.append(f"{key}: declared not run, yet {next(r.label for r in runs if r.selects_package(file.directory))} reaches it")
        if reason is None:
            for name, skipped in reach.skipped_subtests(file, function):
                subkey = f"{file.directory}/{file.path.name}:{name}"
                if subkey in named:
                    matched.add(subkey)
                elif not exempt:
                    findings.append(f"{subkey}: {skipped}")
    for key in sorted(set(named) - matched):
        findings.append(f"{key}: declared not run but no such test")
    return findings


def misplaced_names(index, plan):
    """Named test lists and the packages that define their tests agree in both directions."""
    findings = []
    for recipe, declared in plan.items():
        for name, selection in declared.get("named_selectors", {}).items():
            packages = {package.removeprefix("./") for package in selection["packages"]}
            defined = {}
            for file, function in index.tests():
                if file.directory in packages and function.name in selection["tests"]:
                    defined.setdefault(function.name, set()).add(file.directory)
            findings += [f"{recipe}/{name}: no package of the list defines {test}"
                         for test in selection["tests"] if test not in defined]
            findings += [f"{recipe}/{name}: ./{package} defines none of its tests"
                         for package in sorted(packages.difference(*defined.values()))]
    return findings


def missing_rust(named):
    findings = []
    for key in sorted(named):
        path, _, name = key.partition(":")
        source = ROOT / path
        if not source.is_file() or not re.search(rf"\bfn {re.escape(name)}\b", source.read_text()):
            findings.append(f"{key}: declared not run but no such Rust test")
    return findings


def main():
    module = module_path()
    workflows = load_workflows()
    import yaml
    taskfile = yaml.safe_load((ROOT / "Taskfile.yml").read_text())["tasks"]
    runs = lane_runs(workflows, module, taskfile) + workflow_runs(workflows, module, taskfile)
    index = Index(GO_MODULE, module)
    tags, named, rust = not_run()
    findings = unreached(index, runs, tags, named) + missing_rust(rust)
    for finding in findings:
        print(f"lycaon/{finding}" if not finding.startswith("lycaon-den/") else finding, file=sys.stderr)
    if findings:
        print(f"{len(findings)} tests run in no tier and are not declared not run "
              "(scripts/verification-plan.json not_run)", file=sys.stderr)
    misplaced = misplaced_names(index, catalog()["go"])
    for finding in misplaced:
        print(finding, file=sys.stderr)
    if misplaced:
        print(f"{len(misplaced)} named test lists and packages disagree "
              "(scripts/verification-plan.json named_selectors)", file=sys.stderr)
    return 1 if findings or misplaced else 0
