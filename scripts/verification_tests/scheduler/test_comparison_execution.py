"""Revision-bound evidence display and explicit local receipt comparison."""

import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import unittest
from unittest.mock import patch

import python_coverage
from toolchain import python_tools
import verification_plan
from verification_lifecycle import comparison, provenance
from verification_tests import support


class ComparisonExecutionTests(support.BatchFixture):
    def setUp(self):
        super().setUp()
        live_env = json.loads(support.SCRIPT.with_name("verification-plan.json").read_text())["environment"]
        self.catalog["environment"] = {
            **live_env,
            "prefixes": [*live_env["prefixes"], "FIXTURE_"],
            "comparable_names": [
                *live_env["comparable_names"],
                "FIXTURE_CALLS", "FIXTURE_HOLD", "FIXTURE_RELEASE",
            ],
        }
        self.save_catalog()
        self.env = self.fixture_environment(inherit_host=False)
        self.go_root = self.root / "fake-goroot"
        (self.go_root / "bin").mkdir(parents=True)
        self.go_modcache = self.root / "go-mod"
        self.cached_go_198 = self.go_modcache / "golang.org/toolchain@v0.0.1-go1.98.0.linux-amd64"
        (self.cached_go_198 / "bin").mkdir(parents=True)

        def write_fake_go(path, goroot, version):
            script = f'''#!/usr/bin/env python3
import json, os, sys
if sys.argv[1] == 'env':
 if '-json' in sys.argv:
  assert os.environ.get('GOTOOLCHAIN') == 'local', 'probe must stay offline with GOTOOLCHAIN=local'
  print(json.dumps({{'GOROOT': {str(goroot)!r}, 'GOVERSION': {version!r},
                     'GOMODCACHE': {str(self.go_modcache)!r}, 'GOHOSTOS': 'linux', 'GOHOSTARCH': 'amd64'}}))
 else:
  print('/tmp/verification-fixture-gocache')
else:
 for arg in sys.argv[2:]:
  if arg.startswith('./'): print(json.dumps({{'ImportPath':'fixture/'+arg[2:]}}))
'''
            path.write_text(script)
            path.chmod(0o755)

        write_fake_go(self.go_root / "bin" / "go", self.go_root, "go1.99.0")
        write_fake_go(self.tools / "go", self.go_root, "go1.99.0")
        write_fake_go(self.cached_go_198 / "bin" / "go", self.cached_go_198, "go1.98.0")
        (self.repo / "lycaon" / "go.mod").write_text("module fixture\n\ngo 1.99.0\n")
        (self.repo / ".gitignore").write_text(".task/\n.bin/\n__pycache__/\n*.pyc\n")
        self.git("branch", "-M", "main")
        (self.repo / "scripts" / "extra_tool.py").write_text("VALUE = 1\n")
        (self.repo / "docs").mkdir(exist_ok=True)
        (self.repo / "docs" / "notes.md").write_text("Initial note.\n")
        self.git("add", ".gitignore", "lycaon/go.mod", "scripts/verification-plan.json",
                 "scripts/extra_tool.py", "docs/notes.md")
        self.git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                 "commit", "-qm", "Add cross-language and prose fixtures")
        self.queue.resume()

    def run_task(self, *args, env=None):
        process = self.start(*args, env=env)
        self.collected.add(process)
        out, err = process.communicate()
        return process.returncode, out, err

    def run_compare(self, *args, env=None):
        code, out, err = self.run_task("test:status", "--", "--compare", *args, env=env)
        payload = json.loads(out)
        return code, payload, err

    def complete_receipt(self, *args, env=None):
        code, out, err = self.run_task(*args, env=env)
        self.assertEqual(code, 0, out + err)
        receipts = sorted(self.receipts(), key=lambda r: r.get("finished_at", 0))
        self.assertTrue(receipts, out + err)
        receipt = receipts[-1]
        ref = f"{receipt['batch_id']}/{receipt['request']}"
        return receipt, ref, out, err

    def test_normal_and_background_displays_identify_tested_tree_without_compare(self):
        receipt, ref, out, err = self.complete_receipt("test:digest", "--", "./good")
        combined = out + err
        self.assertIn(receipt["source_tree"], combined)
        self.assertIn(receipt["source_commit"], combined)
        self.assertIn("test:digest", combined)
        self.assertIn("./good", combined)
        self.assertIn("historical receipt", combined)

        # Background job completion and repeated --wait display tested tree, commit, target, and selection.
        code, sub_out, sub_err = self.run_task("--background", "test:digest", "--", "./good")
        self.assertEqual(code, 0, sub_out + sub_err)
        job_id = json.loads(sub_out)["job_id"]
        wait_result = self.wait_result(job_id, 0)
        self.assertEqual(wait_result["names"], ["test:digest"])
        self.assertEqual(wait_result["selection"], ["./good"])
        self.assertEqual(wait_result["source_tree"], receipt["source_tree"])
        self.assertTrue(wait_result["historical"])
        self.assertIsNotNone(wait_result["receipt"])
        # Later edit does not alter historical background result display.
        (self.repo / "docs" / "notes.md").write_text("Later unrelated edit.\n")
        later = self.wait_result(job_id, 0)
        self.assertEqual(later["source_tree"], receipt["source_tree"])
        self.assertTrue(later["historical"])

        # Ordinary rerun executes fresh and returns its own distinct ticket.
        second, second_ref, _, _ = self.complete_receipt("test:digest", "--", "./good")
        self.assertNotEqual(second["request"], receipt["request"])
        self.assertNotEqual(second_ref, ref)
        self.assertNotEqual(second["source_tree"], receipt["source_tree"])

    def test_equivalent_then_each_input_dimension_invalidates_individually(self):
        receipt, ref, _, _ = self.complete_receipt("test:digest", "--", "./good")
        prior_tree = receipt["source_tree"]
        calls_before = len(self.records())

        # Equivalent unchanged request returns 0 without executing or mutating queue/leases.
        code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good")
        self.assertEqual(code, 0, payload)
        self.assertEqual(payload["verdict"], "equivalent")
        self.assertEqual(payload["prior_tree"], prior_tree)
        self.assertEqual(payload["current_tree"], prior_tree)
        self.assertEqual(len(self.records()), calls_before)
        self.assertEqual(self.queue.status()["runs"], [])

        # 1. Python change under a Go target invalidates reuse.
        py_path = self.repo / "scripts" / "extra_tool.py"
        orig_py = py_path.read_text()
        py_path.write_text("VALUE = 2\n")
        try:
            code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good")
            self.assertEqual(code, 1, payload)
            self.assertIn("captured_tree", payload["differences"])
            self.assertNotEqual(payload["current_tree"], prior_tree)
        finally:
            py_path.write_text(orig_py)

        # 2. Unrelated prose change invalidates reuse.
        prose = self.repo / "docs" / "notes.md"
        orig_prose = prose.read_text()
        prose.write_text("Changed prose.\n")
        try:
            code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good")
            self.assertEqual(code, 1, payload)
            self.assertIn("captured_tree", payload["differences"])
        finally:
            prose.write_text(orig_prose)

        # 3. Dirty content change without changing git status shape invalidates reuse.
        prose.write_text("Dirty v1\n")
        dirty_receipt, dirty_ref, _, _ = self.complete_receipt("test:digest", "--", "./good")
        status_before = self.git("status", "--porcelain")
        prose.write_text("Dirty v2\n")
        self.assertEqual(self.git("status", "--porcelain"), status_before)
        code, payload, _ = self.run_compare(dirty_ref, "test:digest", "--", "./good")
        self.assertEqual(code, 1, payload)
        self.assertIn("captured_tree", payload["differences"])
        self.assertNotEqual(payload["current_tree"], dirty_receipt["source_tree"])
        prose.write_text(orig_prose)

        # 4. Versioned Go executable on PATH makes toolchain selection ambiguous -> unverified without executing it.
        wrapper_marker = self.root / "versioned-go-executed"
        versioned_wrapper = self.tools / "go1.98.0"
        versioned_wrapper.write_text(f"#!/bin/sh\necho ran > {str(wrapper_marker)!r}\nexit 0\n")
        versioned_wrapper.chmod(0o755)
        alt_env = {**self.env, "GOTOOLCHAIN": "go1.98.0"}
        try:
            code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good", env=alt_env)
            self.assertEqual(code, 2, payload)
            self.assertIn("ambiguous", payload["reason"])
            self.assertFalse(wrapper_marker.exists(), "versioned Go wrapper must never be executed during comparison")
        finally:
            versioned_wrapper.unlink(missing_ok=True)

        # Without a versioned wrapper on PATH, cached Go toolchain change invalidates reuse without network.
        code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good", env=alt_env)
        self.assertEqual(code, 1, payload)
        self.assertIn("actual_tools", payload["differences"])

        # Unprovisioned GOTOOLCHAIN returns 2 (unverified) offline without downloading or sumdb lookup.
        missing_tc_env = {**self.env, "GOTOOLCHAIN": "go1.97.0"}
        code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good", env=missing_tc_env)
        self.assertEqual(code, 2, payload)
        self.assertIn("unavailable offline", payload["reason"])

        # 5. Resource budget change invalidates reuse.
        res_env = {**self.env, "PW_TEST_WORKERS": "2"}
        code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good", env=res_env)
        self.assertEqual(code, 1, payload)
        self.assertIn("resources", payload["differences"])

        # 6. Selection change invalidates reuse.
        code, payload, _ = self.run_compare(ref, "test:digest", "--", "./shared")
        self.assertEqual(code, 1, payload)
        self.assertIn("selection", payload["differences"])

        # 7. Flags / race mode change invalidates reuse.
        code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good", "-race")
        self.assertEqual(code, 1, payload)
        self.assertTrue({"selection", "stages_flags_or_resources"} & set(payload["differences"]))

        # 8. Comparison base change invalidates reuse.
        first_commit = self.git("rev-parse", "HEAD~1").strip()
        base_env = {**self.env, "PW_CHANGE_BASE": first_commit}
        code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good", env=base_env)
        self.assertEqual(code, 1, payload)
        self.assertIn("comparison_base", payload["differences"])

        # 9. Platform change invalidates reuse (verified directly on the sealed provenance).
        fake_platform = {"platform": "other-os", "system": "OtherOS", "architecture": "riscv64", "glibc": None}
        with (patch.object(provenance, "platform_identity", return_value=fake_platform),
              patch.object(verification_plan, "CATALOG", self.scripts / "verification-plan.json"),
              patch.object(verification_plan, "GO_MODULE", self.repo / "lycaon"),
              patch.object(verification_plan, "TASKFILE", self.repo / "Taskfile.yml")):
            code, payload = comparison.compare_receipt(
                self.repo, ["--compare", ref, "test:digest", "--", "./good"],
                environment=self.env, binary=str(self.repo / "task"),
            )
        self.assertEqual(code, 1, payload)
        self.assertIn("platform", payload["differences"])

        # 10. Staged worktree input change invalidates reuse when declared required by the catalog.
        self.catalog["worktree_inputs"] = {"gitengine": {"go_recipes": True}}
        self.save_catalog()
        support.stage_fixture_gitengine(self.repo, git_version="9.9.9")
        (self.repo / ".gitignore").write_text(".task/\n.bin/\n__pycache__/\n*.pyc\nlycaon-den/src-tauri/engine-root/gitengine/\n")
        self.git("add", ".gitignore", "scripts/verification-plan.json", "lycaon/config/gitengine/pin.yaml")
        self.git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
                 "commit", "-qm", "Stage gitengine fixture")
        staged_receipt, staged_ref, _, _ = self.complete_receipt("test:digest", "--", "./good")
        extra = self.repo / "lycaon-den" / "src-tauri" / "engine-root" / "gitengine" / "bin" / "extra"
        extra.write_text("changed\n")
        code, payload, _ = self.run_compare(staged_ref, "test:digest", "--", "./good")
        self.assertEqual(code, 1, payload)
        self.assertIn("staged_worktree_inputs", payload["differences"])
        self.assertEqual(payload["prior_tree"], staged_receipt["source_tree"])
        self.assertEqual(payload["current_tree"], staged_receipt["source_tree"])

        # Escaping symlink inside staged worktree input returns 2 (unverified).
        extra.unlink()
        extra.symlink_to(self.repo / "source.txt")
        code, payload, _ = self.run_compare(staged_ref, "test:digest", "--", "./good")
        self.assertEqual(code, 2, payload)
        self.assertIn("escaping symlink", payload["reason"])
        extra.unlink()

        # Confirm ordinary execution still runs fresh after comparison.
        fresh, fresh_ref, _, _ = self.complete_receipt("test:digest", "--", "./good")
        self.assertNotEqual(fresh_ref, ref)
        self.assertGreater(len(self.records()), calls_before)

    def test_interrupted_altered_imported_and_traversal_receipts_are_unverified(self):
        # Interrupted/cancelled run cannot be reused.
        self.queue.pause("fixture")
        self.hold.touch()
        running = self.start("build")
        self.queued(1)
        self.queue.resume()
        self.await_condition(lambda: bool(self.records()))
        os.kill(running.pid, signal.SIGTERM)
        running.communicate()
        self.release.touch()
        self.await_condition(lambda: not self.queue.status()["runs"])
        cancelled = self.receipts()[-1]
        code, payload, _ = self.run_compare(f"{cancelled['batch_id']}/{cancelled['request']}", "build")
        self.assertEqual(code, 2, payload)
        self.assertEqual(payload["verdict"], "unverified")
        self.hold.unlink(missing_ok=True)
        self.release.unlink(missing_ok=True)

        # Completed pass, then tamper with receipt -> unverified.
        receipt, ref, _, _ = self.complete_receipt("test:digest", "--", "./good")
        batch_dir = self.artifacts / "verification" / receipt["batch_id"]
        receipt_path = batch_dir / f"{receipt['request']}.json"
        original_text = receipt_path.read_text()
        tampered = json.loads(original_text)
        tampered["reason"] = "tampered"
        receipt_path.write_text(json.dumps(tampered))
        code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good")
        self.assertEqual(code, 2, payload)
        self.assertIn("witness", payload["reason"])
        receipt_path.write_text(original_text)

        # Independent negative control: valid receipt + matching .seal, but mismatched supervisor witness_seals digest.
        finished_path = batch_dir / "finished.json"
        orig_finished = finished_path.read_text()
        mismatched_witness = json.loads(orig_finished)
        mismatched_witness["witness_seals"][receipt["request"]] = "0" * 64
        finished_path.write_text(json.dumps(mismatched_witness))
        try:
            code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good")
            self.assertEqual(code, 2, payload)
            self.assertEqual(payload["verdict"], "unverified")
            self.assertIn("witness", payload["reason"])
        finally:
            finished_path.write_text(orig_finished)

        # Malformed nested record shapes (e.g. truthy non-dict witness_seals) return 2 without traceback.
        malformed_finished = json.loads(orig_finished)
        malformed_finished["witness_seals"] = ["not", "a", "mapping"]
        finished_path.write_text(json.dumps(malformed_finished))
        try:
            code, payload, err = self.run_compare(ref, "test:digest", "--", "./good")
            self.assertEqual(code, 2, payload)
            self.assertEqual(payload["verdict"], "unverified")
            self.assertNotIn("Traceback", err)
        finally:
            finished_path.write_text(orig_finished)

        # Imported seal copied into a new batch directory (without local ref / matching directory) -> unverified.
        imported_id = "a" * 32
        imported_dir = self.artifacts / "verification" / imported_id
        shutil.copytree(batch_dir, imported_dir)
        code, payload, _ = self.run_compare(f"{imported_id}/{receipt['request']}", "test:digest", "--", "./good")
        self.assertEqual(code, 2, payload)
        self.assertEqual(payload["verdict"], "unverified")

        # Traversal and escaping symlink rejected -> unverified.
        for bad_ref in (f"../{receipt['batch_id']}/{receipt['request']}", "/etc/passwd",
                        "not-a-batch/not-a-ticket", "$(touch pwned)/" + receipt["request"]):
            with self.subTest(bad_ref=bad_ref):
                code, payload, _ = self.run_compare(bad_ref, "test:digest", "--", "./good")
                self.assertEqual(code, 2, payload)
                self.assertEqual(payload["verdict"], "unverified")
        self.assertFalse((self.repo / "pwned").exists())

        link_id = "b" * 32
        (self.artifacts / "verification" / link_id).symlink_to(batch_dir)
        code, payload, _ = self.run_compare(f"{link_id}/{receipt['request']}", "test:digest", "--", "./good")
        self.assertEqual(code, 2, payload)
        self.assertIn("symlink", payload["reason"])

    def test_unsupported_targets_missing_tools_empty_env_and_capture_race_return_unverified(self):
        receipt, ref, _, _ = self.complete_receipt("test:digest", "--", "./good")
        # Sealed receipt never stores raw environment values.
        receipt_text = (self.artifacts / "verification" / receipt["batch_id"] / f"{receipt['request']}.json").read_text()
        self.assertNotIn(self.env["PATH"], receipt_text)

        # Unsupported target without authoritative tool declaration runs normally but declines comparison.
        build_receipt, build_ref, _, _ = self.complete_receipt("build")
        self.assertEqual(build_receipt["status"], "passed")
        code, payload, _ = self.run_compare(build_ref, "build")
        self.assertEqual(code, 2, payload)
        self.assertIn("unavailable", payload["reason"])

        # Unsupported or secret declared environment inputs (including empty string "") return 2 (unverified).
        for env_key, env_val in (("UPDATE_REPORT_GOLDEN", "1"), ("PW_TEST_REPLAY_MANIFEST", "/tmp/replay.json"),
                                 ("LYCAON_BROWSER_BIN", "/usr/bin/chromium"), ("GITHUB_TOKEN", "super-secret-value"),
                                 ("GITHUB_TOKEN", ""), ("PW_UNKNOWN_FLAG", ""),
                                 ("OPENGREP", "/engines/a/opengrep.bin")):
            with self.subTest(env_key=env_key, env_val=env_val):
                code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good",
                                                    env={**self.env, env_key: env_val})
                self.assertEqual(code, 2, payload)
                self.assertIn("unsupported environment inputs", payload["reason"])
                self.assertIn(env_key, payload["reason"])
                if len(env_val) > 4:
                    self.assertNotIn(env_val, json.dumps(payload))

        # A run with a development engine is never evidence for the pinned one.
        _, engine_ref, _, _ = self.complete_receipt(
            "test:digest", "--", "./good", env={**self.env, "OPENGREP": "/engines/a/opengrep.bin"})
        code, payload, _ = self.run_compare(engine_ref, "test:digest", "--", "./good")
        self.assertEqual(code, 2, payload)
        self.assertIn("OPENGREP", payload["reason"])

        # Missing required tool returns 2 (unverified) rather than matching None == None.
        with (patch.object(provenance.shutil, "which", return_value=None),
              patch.object(verification_plan, "CATALOG", self.scripts / "verification-plan.json"),
              patch.object(verification_plan, "GO_MODULE", self.repo / "lycaon"),
              patch.object(verification_plan, "TASKFILE", self.repo / "Taskfile.yml")):
            with self.assertRaises(comparison.ComparisonUnverified):
                comparison.compare_receipt(
                    self.repo, ["--compare", ref, "test:digest", "--", "./good"],
                    environment=self.env, binary=str(self.repo / "task"),
                )

        # Ordinary verification survives unavailable comparison metadata and comparison returns unverified.
        surviving, surviving_ref, _, _ = self.complete_receipt(
            "test:digest", "--", "./good", env={**self.env, "PW_CHANGE_BASE": "not-a-valid-commit-oid"}
        )
        self.assertEqual(surviving["status"], "passed")
        code, payload, _ = self.run_compare(surviving_ref, "test:digest", "--", "./good")
        self.assertEqual(code, 2, payload)
        self.assertIn("comparison base", payload["reason"])

        # Probe timeout returns 2 (unverified) without escaping or waiting.
        with (patch.object(provenance.subprocess, "run", side_effect=subprocess.TimeoutExpired(["go"], 30)),
              patch.object(verification_plan, "CATALOG", self.scripts / "verification-plan.json"),
              patch.object(verification_plan, "GO_MODULE", self.repo / "lycaon"),
              patch.object(verification_plan, "TASKFILE", self.repo / "Taskfile.yml")):
            buf = []
            with patch("builtins.print", side_effect=buf.append):
                rc = comparison.run_status(None, self.repo, ["--compare", ref, "test:digest", "--", "./good"],
                                           binary=str(self.repo / "task"))
            self.assertEqual(rc, 2)
            timeout_payload = json.loads(buf[-1])
            self.assertEqual(timeout_payload["verdict"], "unverified")
            self.assertIn("timed out", timeout_payload["reason"])

        # Sentinel in tool stderr never leaks into ordinary receipts or comparison output, and normal pass survives.
        sentinel = "SENTINEL_STDERR_LEAK_98765"
        orig_go = (self.tools / "go").read_text()
        (self.tools / "go").write_text(
            f"#!/usr/bin/env python3\nimport json, sys\n"
            f"if sys.argv[1] == 'env' and '-json' in sys.argv:\n"
            f" print({sentinel!r}, file=sys.stderr); sys.exit(1)\n"
            f"if sys.argv[1] == 'env': print('/tmp/verification-fixture-gocache')\n"
            f"else:\n"
            f" for arg in sys.argv[2:]:\n"
            f"  if arg.startswith('./'): print(json.dumps({{'ImportPath':'fixture/'+arg[2:]}}))\n"
        )
        (self.tools / "go").chmod(0o755)
        try:
            sentinel_receipt, sentinel_ref, _, _ = self.complete_receipt("test:digest", "--", "./good")
            self.assertEqual(sentinel_receipt["status"], "passed")
            raw_receipt = (
                self.artifacts / "verification" / sentinel_receipt["batch_id"] / f"{sentinel_receipt['request']}.json"
            ).read_text()
            self.assertNotIn(sentinel, raw_receipt)
            code, payload, err = self.run_compare(sentinel_ref, "test:digest", "--", "./good")
            self.assertEqual(code, 2, payload)
            self.assertNotIn(sentinel, json.dumps(payload) + err)
        finally:
            (self.tools / "go").write_text(orig_go)
            (self.tools / "go").chmod(0o755)

        # Capture race (source never settles during capture) returns 2 (unverified).
        racy_snapshot = self.scripts / "test-source-snapshot.sh"
        orig_snapshot = racy_snapshot.read_text()
        racy_snapshot.write_text("#!/usr/bin/env bash\necho 'source did not settle' >&2\nexit 1\n")
        racy_snapshot.chmod(0o755)
        try:
            code, payload, _ = self.run_compare(ref, "test:digest", "--", "./good")
            self.assertEqual(code, 2, payload)
            self.assertIn("source capture failed", payload["reason"])
        finally:
            racy_snapshot.write_text(orig_snapshot)
            racy_snapshot.chmod(0o755)

    def test_plain_status_and_controls_preserved(self):
        # Plain status subcommand still returns queue JSON and does not queue.
        plain = subprocess.run([sys.executable, str(self.scripts / "test-execution.py"), "status"],
                               cwd=self.repo, env=self.env, capture_output=True, text=True)
        self.assertEqual(plain.returncode, 0, plain.stdout + plain.stderr)
        status = json.loads(plain.stdout)
        self.assertIn("runs", status)
        self.assertIn("capacity", status)
        self.assertFalse(support.execution.scheduled_task(["test:status"]))
        # Unknown status option fails with exit 2.
        code, out, err = self.run_task("test:status", "--", "--unknown")
        self.assertEqual(code, 2, out + err)
        self.assertEqual(json.loads(out)["verdict"], "unverified")
        # Combining test:status with another task is still refused.
        code, out, err = self.run_task("test:status", "build")
        self.assertEqual(code, 2, out + err)

    def test_python_coverage_startup_restores_env_while_measuring_children(self):
        tools = python_tools.prepared(python_coverage.REQUIREMENTS)
        python, data = python_coverage.environment(
            self.root / "cov-harness", [tools], ["scripts/verification_lifecycle/comparison.py"],
        )
        cov_env = {**self.env, "PATH": f"{python.parent}{os.pathsep}{self.env['PATH']}"}
        cov_env.pop("COVERAGE_PROCESS_START", None)
        # Child under coverage venv does not see leaked COVERAGE_PROCESS_START, yet still starts coverage.
        probe = subprocess.run(
            [str(python), "-c", "import json, os; print(json.dumps(os.environ.get('COVERAGE_PROCESS_START')))"],
            cwd=self.repo, env=cov_env, capture_output=True, text=True, check=True,
        )
        self.assertIsNone(json.loads(probe.stdout))
        self.assertTrue(list(data.glob("started.*")), "coverage startup did not run in child")

        # Explicitly set COVERAGE_PROCESS_START is preserved so production still rejects it.
        explicit = subprocess.run(
            [str(python), "-c", "import json, os; print(json.dumps(os.environ.get('COVERAGE_PROCESS_START')))"],
            cwd=self.repo, env={**cov_env, "COVERAGE_PROCESS_START": "/tmp/caller-cov"},
            capture_output=True, text=True, check=True,
        )
        self.assertEqual(json.loads(explicit.stdout), "/tmp/caller-cov")

        # Real receipt + compare running through the coverage venv succeeds even when the parent
        # workflow exports a foreign PW_CHANGE_BASE and hosted CI keys, and measures child lines.
        with patch.dict(os.environ, {
            "PW_CHANGE_BASE": "0000000000000000000000000000000000000000",
            "GITHUB_ACTIONS": "true",
            "CARGO_NET_OFFLINE": "true",
        }):
            isolated_env = {**self.fixture_environment(inherit_host=False),
                            "PATH": f"{python.parent}{os.pathsep}{self.env['PATH']}"}
        self.assertNotIn("PW_CHANGE_BASE", isolated_env)
        self.assertNotIn("GITHUB_ACTIONS", isolated_env)
        run = self.run_queued(
            [str(python), str(self.scripts / "test-execution.py"), "task", "--",
             str(self.repo / "task"), str(self.repo), "test:digest", "--", "./good"],
            cwd=self.repo, env=isolated_env, capture_output=True, text=True,
        )
        self.assertEqual(run.returncode, 0, run.stdout + run.stderr)
        receipt = sorted(self.receipts(), key=lambda r: r.get("finished_at", 0))[-1]
        ref = f"{receipt['batch_id']}/{receipt['request']}"
        cmp_run = self.run_queued(
            [str(python), str(self.scripts / "test-execution.py"), "task", "--",
             str(self.repo / "task"), str(self.repo), "test:status", "--", "--compare", ref,
             "test:digest", "--", "./good"],
            cwd=self.repo, env=isolated_env, capture_output=True, text=True,
        )
        self.assertEqual(cmp_run.returncode, 0, cmp_run.stdout + cmp_run.stderr)
        self.assertEqual(json.loads(cmp_run.stdout)["verdict"], "equivalent")
        # Explicitly passing an unresolvable foreign PW_CHANGE_BASE still reports unverified (2).
        foreign_cmp = self.run_queued(
            [str(python), str(self.scripts / "test-execution.py"), "task", "--",
             str(self.repo / "task"), str(self.repo), "test:status", "--", "--compare", ref,
             "test:digest", "--", "./good"],
            cwd=self.repo,
            env={**isolated_env, "PW_CHANGE_BASE": "0000000000000000000000000000000000000000"},
            capture_output=True, text=True,
        )
        self.assertEqual(foreign_cmp.returncode, 2, foreign_cmp.stdout + foreign_cmp.stderr)
        self.assertEqual(json.loads(foreign_cmp.stdout)["verdict"], "unverified")
        source = "scripts/verification_lifecycle/comparison.py"
        measured = python_coverage.read_measurements(self.scripts.parent, data, [source], self.root / "cov-reader", tools)
        self.assertTrue(measured[source].executed, "child comparison execution was not measured by coverage")


if __name__ == "__main__":
    unittest.main()
