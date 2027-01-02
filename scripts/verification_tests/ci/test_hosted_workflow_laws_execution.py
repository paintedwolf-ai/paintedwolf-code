"""Hosted CI structure: required aggregates, draft admission, certification, caches and pinned actions."""
from functools import cache
import json
from pathlib import Path
import runpy
import unittest

import yaml

from ci_policy import hosted_plan
from verification_lifecycle.worktree_inputs import required_worktree_inputs
import verification_plan
from verification_tests.ci.workflows import (PINNED, ROOT, action, actions, evaluate, invocation, load, render,
                                             scalar, taskfile, truthy, workflow, workflows)


def event(name, **values):
    """A run context for `github.event_name == name`; dotted keys build nested values."""
    context = {"github": {"event_name": name, "event": {}}, "inputs": {}}
    for key, value in values.items():
        node = context
        *parents, leaf = key.split(".")
        for part in parents:
            node = node.setdefault(part, {})
        node[leaf] = value
    return context


DRAFT = event("pull_request", **{"github.event.action": "synchronize", "github.event.pull_request.draft": True})
UNDRAFTED = event("pull_request", **{"github.event.action": "ready_for_review",
                                     "github.event.pull_request.draft": True})
READY = event("pull_request", **{"github.event.action": "synchronize", "github.event.pull_request.draft": False})


# Qualification jobs that check out candidate source directly without controller admission first.
CANDIDATE_CHECKS = set()


def is_verdict(step):
    return any(argv[1:3] == ["scripts/ci_verification.py", "gate"] for argv in step.commands())


def gate_receives_needs(job):
    """The aggregate hands its dependency results to its verdict step as structured data."""
    needs = {name: {"result": "failure"} for name in job.needs}
    rendered = [render(value, {"needs": needs}) for step in job.steps for value in step.env.values()]
    return any(isinstance(value, str) and value.startswith("{") and json.loads(value) == needs for value in rendered)


class RequiredAggregateLaws(unittest.TestCase):
    def test_each_aggregate_judges_every_blocking_job_even_after_failures(self):
        for name, gate in (("ci", "check"), ("nightly-verification", "nightly"), ("qualification", "qualification")):
            with self.subTest(workflow=name):
                jobs = workflow(name).jobs
                # A job that cannot fail the run, or that reports the aggregate's own result, is not a dependency.
                blocking = {job for job, spec in jobs.items()
                            if job != gate and not spec.continues and gate not in spec.ancestors()}
                self.assertEqual(set(jobs[gate].needs), blocking)
                self.assertTrue(truthy(evaluate(jobs[gate].condition or "success()", event("schedule"), "failure")))
                self.assertFalse(truthy(evaluate(jobs[gate].condition or "success()", event("schedule"), "cancelled")))
                self.assertTrue(gate_receives_needs(jobs[gate]))

    def test_reusable_verification_fails_with_its_plan_or_any_matrix_job(self):
        jobs = workflow("verification").jobs
        matrix = [job for job in jobs.values() if "matrix" in (job.raw.get("strategy") or {})]
        self.assertEqual(len(matrix), 1)
        execution = matrix[0]
        self.assertTrue(execution.needs)
        downstream = {name for name, spec in jobs.items()
                      if execution.name in spec.needs and not spec.continues}
        self.assertEqual(set(jobs), {execution.name, *execution.needs, *downstream})
        self.assertFalse(any(job.continues for job in jobs.values()))
        # Only an empty selection skips execution; anything selected runs.
        outputs = lambda matrix: {"needs": {plan: {"outputs": {"matrix": matrix}} for plan in execution.needs}}
        self.assertFalse(truthy(evaluate(execution.condition or "true", outputs('{"include":[]}'))))
        self.assertTrue(truthy(evaluate(execution.condition or "true", outputs('{"include":[{"lane":"x"}]}'))))
        self.assertIs(execution.raw["strategy"]["fail-fast"], False)
        self.assertFalse(any(step.continues for name in (execution.name, *execution.needs)
                             for step in jobs[name].steps))


class DraftAdmissionLaws(unittest.TestCase):
    def test_a_draft_spends_no_runner_and_cannot_satisfy_the_required_check(self):
        ci = workflow("ci")
        self.assertIn("ready_for_review", ci.trigger("pull_request")["types"])
        for name in ("static", "fast"):
            condition = ci.jobs[name].condition
            self.assertFalse(truthy(evaluate(condition, DRAFT)), name)
            self.assertTrue(truthy(evaluate(condition, UNDRAFTED)), name)
            self.assertTrue(truthy(evaluate(condition, READY)), name)
        group = ci.raw["concurrency"]["group"]
        self.assertNotEqual(render(group, DRAFT), render(group, READY))
        check = ci.jobs["check"]
        for action in ci.trigger("pull_request")["types"]:
            for draft in (False, True):
                context = event("pull_request", **{"github.event.action": action,
                                                   "github.event.pull_request.draft": draft})
                expected = not draft or action == "ready_for_review"
                for status in ("success", "failure", "cancelled"):
                    with self.subTest(action=action, draft=draft, status=status):
                        self.assertEqual(truthy(evaluate(check.condition, context, status)),
                                         expected and status != "cancelled")
                self.assertEqual(render(check.raw["name"], context) == "check", expected)
        self.assertNotEqual(render(check.raw["name"], DRAFT), "check")
        diagnostic = event("workflow_dispatch", **{"inputs.lane": "behavior"})
        self.assertNotEqual(render(check.raw["name"], diagnostic), "check")
        verdicts = [step for step in check.steps if is_verdict(step)]
        self.assertTrue(verdicts)
        self.assertTrue(all(any(render(value, DRAFT) is True for value in step.env.values()) for step in verdicts))

    def test_the_required_check_cannot_fail_on_cleanup_and_only_cleanup_holds_its_token(self):
        check = workflow("ci").jobs["check"]
        self.assertEqual(check.permissions.get("actions"), "write")
        for step in check.checkouts():
            self.assertEqual(step.inputs.get("persist-credentials"), "false")
        holders = [step for step in check.steps if any("github.token" in value for value in step.env.values())]
        self.assertTrue(holders)
        for step in holders:
            self.assertFalse(is_verdict(step))
            self.assertTrue(step.continues)
            self.assertLess(step.raw["timeout-minutes"], check.raw["timeout-minutes"])


class CertificationLaws(unittest.TestCase):
    def setUp(self):
        self.dco = workflow("dco")
        (self.job,) = self.dco.jobs.values()

    def test_certification_is_one_serialized_publisher_with_least_privilege(self):
        writes = {scope for scope, level in self.dco.permissions.items() if level == "write"}
        self.assertEqual(writes, {"checks", "statuses"})
        self.assertFalse(self.job.permissions)
        self.assertFalse(any(step.continues for step in self.job.steps))
        for step in self.job.checkouts():
            self.assertEqual(step.inputs.get("persist-credentials"), "false")

    def test_queue_recovery_and_ordinary_certification_run_the_same_pinned_checker(self):
        queue = event("workflow_dispatch", **{"inputs.queue_ref": "refs/heads/gh-readonly-queue/main/pr-1",
                                              "inputs.queue_sha": "a" * 40, "inputs.pull_request": ""})
        manual = event("workflow_dispatch", **{"inputs.pull_request": "12", "inputs.queue_ref": "",
                                               "inputs.queue_sha": ""})
        runs = lambda context: [step for step in self.job.steps
                                if truthy(evaluate(step.condition or "true", context))]
        (shared,) = [step for step in runs(manual)]
        self.assertRegex(shared.uses, PINNED)
        repository, revision = shared.uses.split("@")
        queued = runs(queue)
        self.assertNotIn(shared, queued)
        checker = [step for step in queued if step.inputs.get("repository") == repository]
        self.assertEqual([step.inputs["ref"] for step in checker], [revision])
        self.assertTrue(any(revision in step.env.values() for step in queued))

    def test_completed_run_fallback_follows_ci_and_manual_routes_stay_distinct(self):
        self.assertEqual(self.dco.trigger("workflow_run")["workflows"], [workflow("ci").name])
        inputs = self.dco.dispatch_inputs()
        self.assertTrue(inputs)
        for name, spec in inputs.items():
            self.assertIs(spec.get("required", False), False, name)


class CacheAndActionLaws(unittest.TestCase):
    def test_cache_writes_happen_only_on_trusted_main(self):
        base_inputs = {
            "save": "true",
            "save-caches": "true",
            "lookup-only": "false",
            "tools": "all",
            "nix": "true",
            "playwright": "true",
            "go": "true",
            "cargo": "true",
            "rust": "true",
            "bun": "true",
        }
        # Set every save/enable input to true and cache-hit to false so github.ref alone decides saving.
        steps_ctx = {
            step.raw["id"]: {"outputs": {"cache-hit": "false"}}
            for name in actions()
            for step in action(name)
            if step.raw.get("id")
        }
        branch = {**event("pull_request", **{"github.ref": "refs/heads/feature"}), "inputs": base_inputs, "steps": steps_ctx}
        main_ref = {**event("push", **{"github.ref": "refs/heads/main"}), "inputs": base_inputs, "steps": steps_ctx}
        writes = 0
        for name in actions():
            for step in action(name):
                guard = None
                if step.action() in {"actions/cache", "actions/cache/save"}:
                    guard = step.condition or "true"
                elif step.action() == "Swatinem/rust-cache":
                    guard = step.inputs.get("save-if", "true")
                if guard is not None:
                    writes += 1
                    for os_name in ("Linux", "macOS"):
                        self.assertFalse(
                            truthy(evaluate(guard, {**branch, "runner": {"os": os_name}})),
                            f"{name}: {step.uses} allowed save on feature branch ({os_name})",
                        )
                    self.assertTrue(
                        any(truthy(evaluate(guard, {**main_ref, "runner": {"os": os_name}})) for os_name in ("Linux", "macOS")),
                        f"{name}: {step.uses} never permitted save on refs/heads/main",
                    )
        self.assertTrue(writes)

    def test_release_and_qualification_consumers_disable_setup_caches_and_prefix_fallback(self):
        # Workflows that qualify a bound source or reach a deployment environment restore only exact keys.
        strict = [spec for spec in workflows()
                  if any(job.environment for job in spec.jobs.values())
                  or any("ci_policy.qualification_source" in step.modules()
                         for job in spec.jobs.values() for step in job.steps)]
        exact = [name for name in actions()
                 if "exact-key" in (load(f".github/actions/{name}/action.yml").get("inputs") or {})]
        self.assertTrue(strict)
        self.assertTrue(exact)
        exact_actions = {f"./.github/actions/{name}" for name in exact}
        for spec in strict:
            for job in spec.jobs.values():
                for step in job.steps:
                    if step.action() == "actions/setup-go":
                        self.assertEqual(str(step.inputs.get("cache")).lower(), "false", f"{spec.path}.{job.name}")
                    elif step.action() == "oven-sh/setup-bun":
                        self.assertEqual(str(step.inputs.get("no-cache")).lower(), "true", f"{spec.path}.{job.name}")
                    elif step.action() in exact_actions:
                        self.assertEqual(str(step.inputs.get("exact-key")).lower(), "true",
                                         f"{spec.path}.{job.name}: {step.action()}")
        # Ordinary development consumers keep prefix fallback; exact-key disables it.
        for name in exact:
            restore = next(step for step in action(name) if step.action() == "actions/cache/restore")
            expr = restore.inputs["restore-keys"]
            outputs = {"paths": {"outputs": {"prefix": "p-", "key_prefix": "p-", "build_key": "p-"}}}
            self.assertEqual(render(expr, {"inputs": {"exact-key": "false", "save": "false", "lookup-only": "false"},
                                           "steps": outputs}), "p-", name)
            self.assertEqual(render(expr, {"inputs": {"exact-key": "true", "save": "false", "lookup-only": "false"},
                                           "steps": outputs}), "", name)

    def test_every_external_action_is_pinned_to_a_commit_and_maintained(self):
        steps = [step for spec in workflows() for job in spec.jobs.values() for step in job.steps]
        steps += [step for name in actions() for step in action(name)]
        external = [step.uses for step in steps if step.uses and not step.uses.startswith("./")]
        self.assertTrue(external)
        for uses in external:
            self.assertRegex(uses, PINNED)
        calls = [job.uses for spec in workflows() for job in spec.jobs.values()
                 if job.uses and not job.uses.startswith("./")]
        for uses in calls:
            self.assertRegex(uses, PINNED)
        updates = yaml.safe_load((ROOT / ".github/dependabot.yml").read_text())["updates"]
        self.assertTrue(any(entry["package-ecosystem"] == "github-actions" and entry.get("schedule")
                            for entry in updates))


class ReferenceLaws(unittest.TestCase):
    def test_every_action_workflow_script_module_and_task_a_workflow_names_exists(self):
        steps = [(spec.path, step) for spec in workflows() for job in spec.jobs.values() for step in job.steps]
        steps += [(f"action {name}", step) for name in actions() for step in action(name)]
        calls = [job.uses for spec in workflows() for job in spec.jobs.values() if job.uses.startswith("./")]
        self.assertTrue(steps)
        # A job may run an action from a second checkout of this repository.
        checkouts = {step.inputs["path"] for _, step in steps
                     if step.action() == "actions/checkout" and step.inputs.get("path") and not step.inputs.get("repository")}
        missing = [uses for uses in calls if not (ROOT / uses).is_file()]
        for source, step in steps:
            if step.uses.startswith("./"):
                local = step.uses
                for path in checkouts:
                    local = local.replace(f"./{path}/", "./", 1)
                if not (ROOT / local / "action.yml").is_file():
                    missing.append(f"{source}: {step.uses}")
            missing += [f"{source}: ./task {task}" for task in step.tasks() if task not in taskfile()]
            for program in step.modules() | {name for name, _ in map(invocation, step.commands())}:
                if program.startswith("scripts/") and "$" not in program and not (ROOT / program).exists():
                    missing.append(f"{source}: {program}")
                elif "." in program and "/" not in program and not program.endswith(".py"):
                    module = program.split(".")
                    candidates = [ROOT / Path(*module), ROOT / "scripts" / Path(*module)]
                    if module[0] in {"scripts", "ci_policy"} and not any(
                            path.with_suffix(".py").is_file() or (path / "__init__.py").is_file() for path in candidates):
                        missing.append(f"{source}: python -m {program}")
        self.assertEqual(missing, [])


class QualificationSourceLaws(unittest.TestCase):
    def test_lanes_check_out_the_selected_source_and_qualification_its_controller(self):
        selected = {"inputs": {"source-sha": "b" * 40}, "github": {"sha": "c" * 40, "workflow_sha": "d" * 40}}
        default = {"inputs": {"source-sha": ""}, "github": selected["github"]}
        for name in ("verification", "platform-verification", "e2e-verification"):
            checkouts = [step for job in workflow(name).jobs.values() for step in job.checkouts()]
            self.assertTrue(checkouts, name)
            for step in checkouts:
                self.assertEqual(render(step.inputs["ref"], selected), "b" * 40, name)
                self.assertEqual(render(step.inputs["ref"], default), "c" * 40, name)
        # Custody starts on the controller to validate the selected tree before checkout.
        candidate = {**selected, "needs": {"source": {"outputs": {"source-sha": "e" * 40}}}}
        refs = {job.name: {render(step.inputs.get("ref", ""), candidate) for step in job.checkouts()}
                for job in workflow("qualification").jobs.values() if job.checkouts()}
        self.assertEqual({name for name, found in refs.items() if found == {"e" * 40}}, CANDIDATE_CHECKS)
        self.assertEqual({name for name, found in refs.items() if found == {"d" * 40}}, set(refs) - CANDIDATE_CHECKS)

    def test_qualification_candidate_jobs_validate_the_bound_source_before_candidate_setup(self):
        for job_name in ("static", "custody"):
            with self.subTest(job=job_name):
                checkout, binding = workflow("qualification").jobs[job_name].steps[:2]
                self.assertEqual(checkout.action(), "actions/checkout")
                self.assertEqual(str(checkout.inputs["fetch-depth"]), "0")
                self.assertEqual(str(checkout.inputs["persist-credentials"]).lower(), "false")
                self.assertEqual(binding.env["QUALIFICATION_RECORD"], "${{ needs.source.outputs.record }}")
                self.assertEqual(binding.raw["run"], "python3 -m ci_policy.qualification_source checkout")
                self.assertEqual((binding.condition, binding.continues), ("", False))

    def test_nightly_fuzz_publication_and_linux_candidates_bind_trusted_controllers(self):
        fuzz = workflow("nightly").jobs["file-fuzz-findings"]
        (checkout,) = fuzz.checkouts()
        self.assertEqual(render(checkout.inputs["ref"], {"github": {"workflow_sha": "d" * 40}}), "d" * 40)
        admitted_main = {
            "github": {"ref": "refs/heads/main"},
            "needs": {"source": {"result": "success", "outputs": {"on-main": "true"}}},
            "inputs": {"suite": "all"},
        }
        # Legitimate fuzz failure on admitted main still publishes validated findings.
        for suite in ("all", "fuzz", ""):
            with self.subTest(admitted_suite=suite):
                ctx = {**admitted_main, "inputs": {"suite": suite}}
                self.assertTrue(truthy(evaluate(fuzz.condition, ctx, "failure")))
        # Failed source admission, non-main dispatch, untrusted output, cancel, or other suites never publish.
        refused = [
            ("failed admission", {**admitted_main, "needs": {"source": {"result": "failure", "outputs": {"on-main": ""}}}}, "failure"),
            ("non-main ref", {**admitted_main, "github": {"ref": "refs/heads/topic"}}, "failure"),
            ("untrusted output", {**admitted_main, "needs": {"source": {"result": "success", "outputs": {"on-main": "false"}}}}, "failure"),
            ("cancelled", admitted_main, "cancelled"),
            ("unrelated suite", {**admitted_main, "inputs": {"suite": "race"}}, "failure"),
        ]
        for label, ctx, status in refused:
            with self.subTest(refused=label):
                self.assertFalse(truthy(evaluate(fuzz.condition, ctx, status)))

        candidates = workflow("linux-candidates")
        self.assertIn("source", candidates.jobs)
        self.assertEqual(candidates.jobs["prepare"].needs, ["source"])
        self.assertIn("source_tree", candidates.jobs["prepare"].raw["with"])

        # Reusable release/rehearsal workflows require source_tree / source-tree.
        for wf_name, key in (("release-prepare", "source_tree"), ("release-rehearsal", "source-tree"),
                             ("nightly-verification", "source-tree")):
            inputs = workflow(wf_name).trigger("workflow_call")["inputs"]
            self.assertIs(inputs[key].get("required"), True, f"{wf_name}.{key}")

    def test_qualification_publishes_only_its_completed_attempt_receipt(self):
        job = workflow("qualification").jobs["qualification"]
        self.assertTrue(truthy(evaluate(job.condition, event("workflow_dispatch"), "failure")))
        self.assertFalse(truthy(evaluate(job.condition, event("workflow_dispatch"), "cancelled")))
        receipt = next(index for index, step in enumerate(job.steps)
                       if any("needs" in value for value in step.env.values()))
        self.assertTrue(gate_receives_needs(job))
        uploads = [(index, step) for index, step in enumerate(job.steps)
                   if step.action() == "actions/upload-artifact"]
        self.assertTrue(uploads)
        for index, step in uploads:
            self.assertGreater(index, receipt)
            self.assertEqual((step.condition, step.continues), ("", False))
            self.assertEqual(step.inputs["if-no-files-found"], "error")
            first = render(step.inputs["name"], {"github": {"run_attempt": 1}})
            second = render(step.inputs["name"], {"github": {"run_attempt": 2}})
            self.assertNotEqual(first, second)


class RehearsalConcurrencyLaws(unittest.TestCase):
    def test_installed_desktop_rehearsal_serializes_per_architecture_outside_maintenance(self):
        rehearsal = workflow("linux-installed-desktop-rehearsal")
        writes = {scope for scope, level in rehearsal.permissions.items() if level == "write"}
        self.assertEqual(writes, set())
        concurrency = rehearsal.raw["concurrency"]
        self.assertIs(concurrency["cancel-in-progress"], False)
        amd64 = render(concurrency["group"], event("workflow_dispatch", **{"inputs.architecture": "amd64"}))
        arm64 = render(concurrency["group"], event("workflow_dispatch", **{"inputs.architecture": "arm64"}))
        self.assertNotEqual(amd64, arm64)
        self.assertNotIn("maintenance", {amd64, arm64})


@cache
def _action_defaults(name):
    inputs = load(f".github/actions/{name}/action.yml").get("inputs", {})
    return {key: scalar(spec.get("default")) for key, spec in inputs.items()}


def _commands(step, context):
    """Expand local actions in execution order, including their own consumers."""
    if step.action().startswith("./.github/actions/"):
        name = step.action().removeprefix("./.github/actions/")
        supplied = {key: scalar(render(value, context)) for key, value in step.inputs.items()}
        nested = {**context, "inputs": {**_action_defaults(name), **supplied}}
        for child in action(name):
            if truthy(evaluate(child.condition or "true", nested)):
                yield from _commands(child, nested)
    else:
        for argv in step.commands():
            yield step, argv


_SUDO_VALUE_FLAGS = frozenset({"-u", "-g", "-C", "-h", "-p", "-r", "-t", "--user", "--group", "--host", "--prompt", "--role", "--type"})
_ENV_VALUE_FLAGS = frozenset({"-u", "-C", "-S", "--unset", "--chdir", "--split-string"})
_TIMEOUT_VALUE_FLAGS = frozenset({"-k", "-s", "--kill-after", "--signal"})
_EXEC_VALUE_FLAGS = frozenset({"-a"})


def _task_arguments(argv):
    """Return arguments passed to `./task` or `task` at command position.

    `echo` and `printf` never launch a task. Known wrappers (`env`, `sudo`, `timeout`, `exec`,
    and leading `VAR=val` assignments) are peeled before checking for `./task` / `task`. If
    `./task` appears after an unrecognized wrapper, raise ValueError naming the command line.
    """
    if not argv or argv[0] in {"echo", "printf"}:
        return None
    index = 0
    while index < len(argv):
        token = argv[index]
        if "=" in token and not token.startswith(("-", "./", "/")):
            index += 1
            continue
        if token == "env":
            index += 1
            while index < len(argv):
                cur = argv[index]
                if cur == "--":
                    index += 1
                    break
                if cur in _ENV_VALUE_FLAGS:
                    index += 2
                    continue
                if cur.startswith("-") or ("=" in cur and not cur.startswith(("./", "/"))):
                    index += 1
                    continue
                break
            continue
        if token == "sudo":
            index += 1
            while index < len(argv):
                cur = argv[index]
                if cur == "--":
                    index += 1
                    break
                if cur in _SUDO_VALUE_FLAGS:
                    index += 2
                    continue
                if cur.startswith("-") or ("=" in cur and not cur.startswith(("./", "/"))):
                    index += 1
                    continue
                break
            continue
        if token == "timeout":
            index += 1
            while index < len(argv):
                cur = argv[index]
                if cur == "--":
                    index += 1
                    break
                if cur in _TIMEOUT_VALUE_FLAGS:
                    index += 2
                    continue
                if cur.startswith("-"):
                    index += 1
                    continue
                break
            # Skip mandatory duration positional argument.
            if index < len(argv):
                index += 1
            continue
        if token == "exec":
            index += 1
            while index < len(argv):
                cur = argv[index]
                if cur == "--":
                    index += 1
                    break
                if cur in _EXEC_VALUE_FLAGS:
                    index += 2
                    continue
                if cur.startswith("-"):
                    index += 1
                    continue
                break
            continue
        if token in {"sh", "/bin/sh", "bash", "/bin/bash"} and index + 3 < len(argv) \
                and argv[index + 1] == "-c" and argv[index + 3] == "--" \
                and argv[index + 2].rstrip().endswith('exec "$@"'):
            index += 4
            continue
        break
    if index < len(argv) and argv[index] in {"./task", "task"}:
        return argv[index + 1:]
    if "./task" in argv:
        raise ValueError(f"unrecognized wrapper before ./task: {' '.join(argv)}")
    return None


_NON_EXECUTING_TASK_FLAGS = frozenset({"--dry", "-n", "--list", "-l", "--list-all", "-a", "--summary", "--help", "-h", "--version"})


class WorktreeInputLaws(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.plan = verification_plan.catalog()
        cls.task_names = staticmethod(runpy.run_path(str(ROOT / "scripts/test-execution.py"))["task_names"])

    def missing_inputs(self, job, label, context, runs=()):
        """Return list of (tasks, missing_item) pairs for any task missing a staged worktree input."""
        provided = {}
        dispatched = False
        missing = []
        for step in job.steps:
            if step.action() == "actions/checkout" and not step.inputs.get("path"):
                provided.clear()
            # Ordinary jobs may have runtime guards. A conditional provider
            # is sufficient only under the same guard. Matrix rows are concrete.
            guard = step.condition.removeprefix("${{").removesuffix("}}").strip()
            if runs:
                if not truthy(evaluate(guard or "true", context)):
                    continue
                guard = ""
            for source, argv in _commands(step, context):
                if argv[:2] == ["bun", "install"] and source.raw.get("working-directory") == "lycaon-den":
                    provided.setdefault("node_modules", set()).add(guard)
                    continue
                if runs and invocation(argv)[0] in {"ci_policy.offline", "scripts/ci_verification.py"}:
                    dispatched = True
                    for names, cli in runs:
                        missing.extend(self._check_needed(provided, guard, names, cli))
                    continue
                args = _task_arguments(argv)
                if args is None:
                    continue
                head = args[:args.index("--")] if "--" in args else args
                if any(flag.split("=", 1)[0] in _NON_EXECUTING_TASK_FLAGS for flag in head):
                    continue
                names = self.task_names(args)
                if not names:
                    continue
                cli = args[args.index("--") + 1:] if "--" in args else []
                missing.extend(self._check_needed(provided, guard, names, cli))
                if "gitengine:fetch" in names:
                    provided.setdefault("gitengine", set()).add(guard)
                if "setup-dev" in names:
                    if "--frontend" in cli:
                        provided.setdefault("node_modules", set()).add(guard)
                    if "--shell-resources" in cli:
                        provided.setdefault("shell_resources", set()).add(guard)
        if runs:
            self.assertTrue(dispatched, label)
        return missing

    def _check_needed(self, provided, guard, names, cli):
        needed, _ = required_worktree_inputs(names, cli, data=self.plan)
        return [
            (names, item)
            for item in needed
            if not {"", guard}.intersection(provided.get(item, ()))
        ]

    def check_inputs(self, job, label, context, runs=()):
        for names, item in self.missing_inputs(job, label, context, runs):
            with self.subTest(job=label, tasks=names, missing=item):
                self.fail(f"{label}: ./task {' '.join(names)} missing earlier {item}")

    def test_every_workflow_job_stages_declared_worktree_inputs_before_calling_task(self):
        for spec in workflows():
            for name, job in spec.jobs.items():
                if spec.path == ".github/workflows/verification.yml" and name == "verify":
                    continue  # Expanded per matrix row below.
                matrix = job.raw.get("strategy", {}).get("matrix", {})
                runners = matrix.get("runner") if isinstance(matrix, dict) else None
                for runner in runners or [job.raw.get("runs-on")]:
                    system = "macOS" if "macos" in str(runner).lower() else "Linux"
                    self.check_inputs(job, f"{spec.path}::{name}", {"runner": {"os": system}})

    def test_hosted_verification_lanes_provision_declared_worktree_inputs(self):
        job = workflow("verification").jobs["verify"]
        lanes = hosted_plan.lanes()
        for profile in sorted(hosted_plan.PROFILES):
            for row in hosted_plan.matrix(profile)["include"]:
                lane = lanes[row["lane"]]
                system = "macOS" if row["runner"].startswith("macos") else "Linux"
                context = {"matrix": row, "inputs": {"profile": profile}, "runner": {"os": system}}
                runs = [([call[0]], lane.get("arguments") or call[2:])
                        for call in hosted_plan.profile_invocations(lane, profile)]
                runs.extend(([call[0]], call[2:]) for call in hosted_plan.admission_runs(lane, None))
                self.check_inputs(job, f"verification.yml::{row['lane']} ({profile})", context, runs)

    def test_non_executing_and_echoed_task_commands_do_not_credit_staging(self):
        from types import SimpleNamespace

        # Known sudo -u wrapper is recognized as a real task launch.
        self.assertEqual(
            _task_arguments(["sudo", "-H", "--preserve-env=PATH", "-u", "pw-repository",
                             "./task", "release:rehearse:pacman-repositories-r2"]),
            ["release:rehearse:pacman-repositories-r2"],
        )
        self.assertEqual(_task_arguments(["env", "-u", "FOO", "./task", "test:short"]), ["test:short"])
        self.assertEqual(_task_arguments(["timeout", "30m", "./task", "test:short"]), ["test:short"])
        self.assertEqual(_task_arguments(["exec", "./task", "test:short"]), ["test:short"])

        # An unrecognized wrapper before ./task fails naming the command line.
        with self.assertRaisesRegex(ValueError, "unknown-wrapper ./task test:short"):
            _task_arguments(["unknown-wrapper", "./task", "test:short"])

        # echo and --dry never earn staging credit for gitengine.
        for fake_cmd in (["echo", "./task", "gitengine:fetch"], ["./task", "--dry", "gitengine:fetch"]):
            with self.subTest(cmd=fake_cmd):
                fake_step = SimpleNamespace(
                    action=lambda: "",
                    inputs={},
                    condition="",
                    raw={},
                    commands=lambda cmd=fake_cmd: [cmd, ["./task", "test:short"]],
                )
                fake_job = SimpleNamespace(steps=[fake_step])
                missing = self.missing_inputs(fake_job, "synthetic::job", {"runner": {"os": "Linux"}})
                self.assertTrue(any(item == "gitengine" for _, item in missing), missing)


if __name__ == "__main__":
    unittest.main()
