"""Behavioral tests for pre-admission and snapshot worktree staged-input checks."""

import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import unittest

SCRIPTS = Path(__file__).resolve().parents[2]
REPO_ROOT = SCRIPTS.parent
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

from ci_policy import hosted_plan
import verification_plan
from verification_lifecycle.worktree_inputs import (
    GITENGINE_REPAIR,
    NODE_MODULES_REPAIR,
    check_gitengine,
    check_node_modules,
    required_worktree_inputs,
    verify_request_inputs,
    verify_worktree_inputs,
)
from verification_tests.support import BatchFixture


def _write_executable(path: Path, body: str):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(body, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


def _stage_usable_gitengine(repo: Path, git_version="2.56.1", lfs_version="3.8.1"):
    base = repo / "lycaon-den" / "src-tauri" / "engine-root" / "gitengine"
    (base / "libexec" / "git-core").mkdir(parents=True, exist_ok=True)
    _write_executable(
        base / "bin" / "git",
        f"#!/bin/sh\necho 'git version {git_version}'\n",
    )
    _write_executable(
        base / "bin" / "git-lfs",
        f"#!/bin/sh\necho 'git-lfs/{lfs_version} (GitHub; linux amd64)'\n",
    )
    return base


def _stage_usable_node_modules(repo: Path, tools=("tsc", "playwright")):
    modules = repo / "lycaon-den" / "node_modules"
    for tool in tools:
        _write_executable(
            modules / ".bin" / tool,
            f"#!/bin/sh\necho '{tool} 1.0.0'\n",
        )
    yjs_pkg = modules / "yjs" / "package.json"
    yjs_pkg.parent.mkdir(parents=True, exist_ok=True)
    yjs_pkg.write_text('{"name":"yjs"}\n', encoding="utf-8")
    return modules


class WorktreeInputResolutionTests(unittest.TestCase):
    def test_live_catalog_resolution_uses_groups_packages_and_arguments(self):
        live = verification_plan.catalog()
        # Group expansion: check-fast needs both gitengine and node_modules.
        needed, _ = required_worktree_inputs(["check-fast"], data=live)
        self.assertEqual(needed, ["gitengine", "node_modules"])

        # Go package selection: gitengine package requires gitengine only; unrelated package requires neither.
        needed, _ = required_worktree_inputs(["test:digest"], ["./internal/gitengine"], data=live)
        self.assertEqual(needed, ["gitengine"])
        needed, _ = required_worktree_inputs(["test:digest"], ["./internal/gitengine/gitengine_test.go"], data=live)
        self.assertEqual(needed, ["gitengine"])
        needed, _ = required_worktree_inputs(["test:digest"], ["-run", "TestFoo", "./internal/sourceblob"], data=live)
        self.assertEqual(needed, [])

        # Frontend and runner scopes require node_modules only, never gitengine.
        for target in ("den:typecheck", "den:lint", "test:runner"):
            needed, _ = required_worktree_inputs([target], data=live)
            self.assertEqual(needed, ["node_modules"], target)

        # Unrelated, repair, and bootstrap scopes require no staged worktree inputs.
        for target in ("lint:fast", "docs:links", "comments:check", "build", "den:test:rust",
                       "decide:test", "gitengine:fetch", "setup-dev"):
            needed, _ = required_worktree_inputs([target], data=live)
            self.assertEqual(needed, [], target)

        # Leg-scoped target arguments: only matching legs require the input.
        leg_spec = {"targets": {"test:confine:linux": ["browser"]}}
        scope_all = verification_plan.resolve_target_scope([("test:confine:linux", [])], data=live)
        scope_browser = verification_plan.resolve_target_scope([("test:confine:linux", ["browser"])], data=live)
        scope_launch = verification_plan.resolve_target_scope([("test:confine:linux", ["launch"])], data=live)
        self.assertTrue(verification_plan.needs_declared_input(leg_spec, scope_all))
        self.assertTrue(verification_plan.needs_declared_input(leg_spec, scope_browser))
        self.assertFalse(verification_plan.needs_declared_input(leg_spec, scope_launch))

    def test_live_hosted_plan_validates_worktree_inputs(self):
        lanes = hosted_plan.lanes()
        self.assertTrue(lanes)
        # Shared resolution preserves engine_free leg semantics for hosted execution.
        runner_lane = next(lane for lane in lanes.values() if "scripts:coverage:changes" in lane["targets"])
        self.assertFalse(hosted_plan.provisioned(runner_lane, "integration")["runtime_engines"])

    def test_usability_probes_reject_stub_directories_and_broken_binaries(self):
        with tempfile.TemporaryDirectory(prefix="worktree-probe-") as tmp:
            root = Path(tmp)
            # Empty gitengine/bin directory is rejected.
            (root / "lycaon-den" / "src-tauri" / "engine-root" / "gitengine" / "bin").mkdir(parents=True)
            self.assertIn(GITENGINE_REPAIR, check_gitengine(root))

            # Executable bit alone on a failing stub is rejected.
            base = root / "lycaon-den" / "src-tauri" / "engine-root" / "gitengine"
            (base / "libexec" / "git-core").mkdir(parents=True)
            _write_executable(base / "bin" / "git", "#!/bin/sh\nexit 1\n")
            _write_executable(base / "bin" / "git-lfs", "#!/bin/sh\necho 'git-lfs/3.8.1'\n")
            self.assertIn(GITENGINE_REPAIR, check_gitengine(root))

            # Empty node_modules/.bin directory is rejected.
            (root / "lycaon-den" / "node_modules" / ".bin").mkdir(parents=True)
            self.assertIn(NODE_MODULES_REPAIR, check_node_modules(root, {"den:typecheck"}))

            # Executable bit alone on a failing tsc stub is rejected.
            _write_executable(root / "lycaon-den" / "node_modules" / ".bin" / "tsc", "#!/bin/sh\nexit 1\n")
            self.assertIn(NODE_MODULES_REPAIR, check_node_modules(root, {"den:typecheck"}))

            # Usable binaries pass.
            _stage_usable_gitengine(root)
            _stage_usable_node_modules(root, tools=("tsc",))
            self.assertIsNone(check_gitengine(root))
            self.assertIsNone(check_node_modules(root, {"den:typecheck"}))

    def test_gitengine_fetch_task_has_no_stale_cache_and_script_revalidates_binaries(self):
        taskfile = (REPO_ROOT / "Taskfile.yml").read_text(encoding="utf-8")
        marker = "  gitengine:fetch:\n"
        start = taskfile.index(marker)
        block = taskfile[start:start + 400].split("\n\n", 1)[0]
        self.assertNotIn("sources:", block)
        self.assertNotIn("generates:", block)

        script = (REPO_ROOT / "scripts" / "gitengine-fetch.sh").read_text(encoding="utf-8")
        self.assertIn("verify_gitengine_versions", script)
        self.assertIn("re-staging", script)


class WorktreeInputAdmissionTests(BatchFixture):
    def setUp(self):
        super().setUp()
        self.catalog["worktree_inputs"] = {
            "gitengine": {
                "targets": {"den:harness:test": []},
                "packages": ["./good"],
            },
            "node_modules": {
                "targets": {"den:harness:test": []},
            },
        }
        self.save_catalog()
        self.git("add", "scripts/verification-plan.json")
        self.git("-c", "user.name=Verification fixture", "-c", "user.email=fixture@example.invalid",
                 "commit", "-qm", "Declare fixture worktree inputs")

    def _queue_entries(self):
        return [p.name for p in self.queue.root.iterdir() if p.name != "queue.lock"]

    def test_missing_input_fails_before_ticket_or_child_in_foreground_and_background(self):
        for prefix in ((), ("--background",)):
            output = self.collect(self.start(*prefix, "test:digest", "--", "./good"), code=2)
            self.assertIn(GITENGINE_REPAIR, output)
            self.assertIn("No verification was queued", output)
            self.assertEqual(self._queue_entries(), [])
            self.assertFalse(self.calls.exists())

            output = self.collect(self.start(*prefix, "den:harness:test", "--", "e2e/fixture.spec.ts"), code=2)
            self.assertIn(GITENGINE_REPAIR, output)
            self.assertIn(NODE_MODULES_REPAIR, output)
            self.assertIn("No verification was queued", output)
            self.assertEqual(self._queue_entries(), [])
            self.assertFalse(self.calls.exists())

    def test_unrelated_scopes_pass_on_empty_worktree(self):
        # Neither build nor test:digest -- ./shared requires gitengine or node_modules.
        self.collect(self.start("build"), code=0)
        self.collect(self.start("test:digest", "--", "./shared"), code=0)
        records = [json.loads(line) for line in self.calls.read_text().splitlines()]
        self.assertTrue(any(r.get("name") == "build" for r in records))
        self.assertTrue(any(r.get("packages") == ["fixture/shared"] for r in records))

    def test_usable_inputs_admit_and_removal_between_submission_and_execution_fails_in_snapshot(self):
        base = _stage_usable_gitengine(self.repo)
        # Hold the queue with an unrelated job, submit test:digest -- ./good while gitengine is usable,
        # then remove gitengine before the queued job reaches snapshot execution.
        self.hold.touch()
        blocker = self.start("build")
        deadline = time.time() + 10
        while not self.calls.exists() and time.time() < deadline:
            time.sleep(0.05)
        self.assertTrue(self.calls.exists(), "blocker never started")

        queued = self.start("test:digest", "--", "./good")
        # Wait until the queued request has passed pre-admission and written its ticket.
        deadline = time.time() + 10
        while len(list(self.queue.root.glob("*.lease"))) < 2 and time.time() < deadline:
            time.sleep(0.05)
        self.assertGreaterEqual(len(list(self.queue.root.glob("*.lease"))), 2)

        shutil.rmtree(base)
        self.release.touch()

        self.collect(blocker, code=0)
        queued_output = self.collect(queued, code=2)
        self.assertIn(GITENGINE_REPAIR, queued_output)
        # The digest child must never have executed for ./good.
        records = [json.loads(line) for line in self.calls.read_text().splitlines()]
        self.assertFalse(any("packages" in r for r in records), f"unexpected digest child calls: {records}")

    def test_reused_snapshot_rejects_dangling_symlink_or_missing_input(self):
        with tempfile.TemporaryDirectory(prefix="reused-snapshot-") as tmp:
            snap = Path(tmp)
            (snap / "lycaon-den").mkdir()
            # Dangling node_modules symlink inside a reused snapshot must fail usability check.
            os.symlink(str(snap / "missing-node-modules"), str(snap / "lycaon-den" / "node_modules"))
            req = {"plan": {"names": ["den:harness:test"]}, "arguments": ["den:harness:test"]}
            with self.assertRaises(ValueError) as ctx:
                verify_request_inputs(snap, req, data=self.catalog)
            self.assertIn("snapshot", str(ctx.exception))
            self.assertIn(NODE_MODULES_REPAIR, str(ctx.exception))
            self.assertIn(GITENGINE_REPAIR, str(ctx.exception))


if __name__ == "__main__":
    unittest.main()
