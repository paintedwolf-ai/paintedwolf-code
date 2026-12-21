"""Behavioral tests for pre-admission and snapshot worktree staged-input checks."""

import hashlib
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import time
import unittest
from unittest.mock import patch

SCRIPTS = Path(__file__).resolve().parents[2]
REPO_ROOT = SCRIPTS.parent
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

from ci_policy import hosted_plan
import verification_plan
from verification_lifecycle.worktree_inputs import (
    GITENGINE_REPAIR,
    NODE_MODULES_REPAIR,
    SHELL_RESOURCES_REPAIR,
    check_gitengine,
    check_node_modules,
    check_shell_resources,
    required_worktree_inputs,
    verify_request_inputs,
    verify_worktree_inputs,
)
from verification_tests.support import BatchFixture, stage_fixture_gitengine, write_fixture_gitengine_pin


def _write_executable(path: Path, body: str):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(body, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


def _copy_gitengine_verifier_and_pin(repo: Path):
    scripts = repo / "scripts"
    scripts.mkdir(parents=True, exist_ok=True)
    for name in ("gitengine-fetch.sh", "sha256.sh"):
        shutil.copy2(SCRIPTS / name, scripts / name)
    write_fixture_gitengine_pin(repo)


def _stage_usable_gitengine(repo: Path):
    return stage_fixture_gitengine(repo)


def _stage_usable_node_modules(repo: Path, tools=("tsc", "vite", "playwright"), packages=("yjs",)):
    modules = repo / "lycaon-den" / "node_modules"
    for tool in tools:
        _write_executable(
            modules / ".bin" / tool,
            f"#!/bin/sh\necho '{tool} 1.0.0'\n",
        )
    for pkg in packages:
        pkg_json = modules / pkg / "package.json"
        pkg_json.parent.mkdir(parents=True, exist_ok=True)
        pkg_json.write_text(json.dumps({"name": pkg}) + "\n", encoding="utf-8")
    return modules


def _stage_shell_resources(repo: Path):
    notices = repo / "lycaon-den" / "src-tauri" / "THIRD-PARTY-NOTICES.md"
    notices.parent.mkdir(parents=True, exist_ok=True)
    notices.write_text("# Third-party notices\n", encoding="utf-8")
    return notices


class WorktreeInputResolutionTests(unittest.TestCase):
    def test_live_catalog_resolution_uses_runtime_contracts_groups_and_consumers(self):
        live = verification_plan.catalog()
        # Group expansion: check-fast needs gitengine and node_modules; check also includes den:test:rust (shell_resources).
        needed, _ = required_worktree_inputs(["check-fast"], data=live)
        self.assertEqual(needed, ["gitengine", "node_modules"])
        needed_check, _ = required_worktree_inputs(["check"], data=live)
        self.assertEqual(needed_check, ["gitengine", "node_modules", "shell_resources"])

        # Git-backed Go verification uses go_recipes minus engine_free (no hardcoded package list).
        for target in ("test:digest", "test:short", "test:full", "test:contract"):
            needed, _ = required_worktree_inputs([target], data=live)
            self.assertEqual(needed, ["gitengine"], target)
        # engine_free Go recipe (test:nativegen:macos) does not require gitengine.
        needed, _ = required_worktree_inputs(["test:nativegen:macos"], data=live)
        self.assertEqual(needed, [])

        # Frontend and runner scopes declare their own requirements under node_modules.consumers.
        for target in ("den:typecheck", "den:lint", "test:runner"):
            needed, _ = required_worktree_inputs([target], data=live)
            self.assertEqual(needed, ["node_modules"], target)

        # Shell resource consumers require shell_resources.
        needed, _ = required_worktree_inputs(["den:test:rust"], data=live)
        self.assertEqual(needed, ["shell_resources"])

        # Unrelated, repair, and bootstrap scopes require no pre-staged inputs.
        for target in ("lint:fast", "docs:links", "comments:check", "build", "decide:test",
                       "gitengine:fetch", "setup-dev", "den:webkit:atspi"):
            needed, _ = required_worktree_inputs([target], data=live)
            self.assertEqual(needed, [], target)
        # den:bundle self-stages gitengine and notices, but requires pre-installed frontend dependencies (tsc, vite).
        needed, _ = required_worktree_inputs(["den:bundle"], data=live)
        self.assertEqual(needed, ["node_modules"])
        needed, _ = required_worktree_inputs(["den:bundle"], ["--pacman-container"], data=live)
        self.assertEqual(needed, ["node_modules"])
        # e2e:den:desktop calls stage-engine.sh --minimal (which does not fetch gitengine), so it requires all three.
        needed, _ = required_worktree_inputs(["e2e:den:desktop"], data=live)
        self.assertEqual(needed, ["gitengine", "node_modules", "shell_resources"])

        # Leg-scoped target arguments: only matching legs require the input.
        leg_spec = {"targets": {"test:confine:linux": ["browser"]}}
        scope_all = verification_plan.resolve_target_scope([("test:confine:linux", [])], data=live)
        scope_browser = verification_plan.resolve_target_scope([("test:confine:linux", ["browser"])], data=live)
        scope_launch = verification_plan.resolve_target_scope([("test:confine:linux", ["launch"])], data=live)
        self.assertTrue(verification_plan.needs_declared_input(leg_spec, scope_all, data=live))
        self.assertTrue(verification_plan.needs_declared_input(leg_spec, scope_browser, data=live))
        self.assertFalse(verification_plan.needs_declared_input(leg_spec, scope_launch, data=live))

    def test_live_hosted_plan_validates_worktree_inputs(self):
        lanes = hosted_plan.lanes()
        self.assertTrue(lanes)
        runner_lane = next(lane for lane in lanes.values() if "scripts:coverage:changes" in lane["targets"])
        self.assertFalse(hosted_plan.provisioned(runner_lane, "integration")["runtime_engines"])

    def test_canonical_verifier_and_probes_reject_missing_pin_bad_platform_and_broken_stubs(self):
        live = verification_plan.catalog()
        with tempfile.TemporaryDirectory(prefix="worktree-probe-") as tmp:
            root = Path(tmp)
            # Missing pin.yaml fails clearly rather than inventing defaults.
            (root / "scripts").mkdir(parents=True)
            shutil.copy2(SCRIPTS / "gitengine-fetch.sh", root / "scripts" / "gitengine-fetch.sh")
            shutil.copy2(SCRIPTS / "sha256.sh", root / "scripts" / "sha256.sh")
            self.assertIn("missing lycaon/config/gitengine/pin.yaml", check_gitengine(root))

            _copy_gitengine_verifier_and_pin(root)
            # Unsupported platform fails clearly.
            with patch.dict(os.environ, {"GITENGINE_TARGET": "sparc64-unknown-invalid"}):
                self.assertIn("does not support sparc64-unknown-invalid", check_gitengine(root))

            # Empty gitengine/bin directory and failing executable stubs are rejected.
            base = root / "lycaon-den" / "src-tauri" / "engine-root" / "gitengine"
            (base / "libexec" / "git-core").mkdir(parents=True)
            _write_executable(base / "bin" / "git", "#!/bin/sh\nexit 1\n")
            _write_executable(base / "bin" / "git-lfs", "#!/bin/sh\necho 'git-lfs/9.8.7'\n")
            self.assertIn(GITENGINE_REPAIR, check_gitengine(root))

            # Wrong Git version is rejected by canonical verifier.
            _write_executable(base / "bin" / "git", "#!/bin/sh\necho 'git version 2.0.0'\n")
            self.assertIn(GITENGINE_REPAIR, check_gitengine(root))

            # Empty node_modules/.bin and failing executable stub are rejected for consumer-declared bins.
            (root / "lycaon-den" / "node_modules" / ".bin").mkdir(parents=True)
            node_spec = live["worktree_inputs"]["node_modules"]
            scope_tc = verification_plan.resolve_target_scope([("den:typecheck", [])], data=live)
            self.assertIn(NODE_MODULES_REPAIR, check_node_modules(root, node_spec, scope_tc))
            _write_executable(root / "lycaon-den" / "node_modules" / ".bin" / "tsc", "#!/bin/sh\nexit 1\n")
            self.assertIn(NODE_MODULES_REPAIR, check_node_modules(root, node_spec, scope_tc))

            # Shell resource missing or empty is rejected; root THIRD-PARTY-NOTICES.md satisfies fallback.
            self.assertIn(SHELL_RESOURCES_REPAIR, check_shell_resources(root))
            notices = root / "lycaon-den" / "src-tauri" / "THIRD-PARTY-NOTICES.md"
            notices.parent.mkdir(parents=True, exist_ok=True)
            notices.write_text("", encoding="utf-8")
            self.assertIn(SHELL_RESOURCES_REPAIR, check_shell_resources(root))
            root_notices = root / "THIRD-PARTY-NOTICES.md"
            root_notices.write_text("# Root notices fallback\n", encoding="utf-8")
            self.assertIsNone(check_shell_resources(root))
            root_notices.unlink()

            # Usable inputs pass all three verifiers.
            _stage_usable_gitengine(root)
            _stage_usable_node_modules(root, tools=("tsc",), packages=("yjs",))
            _stage_shell_resources(root)
            self.assertIsNone(check_gitengine(root))
            self.assertIsNone(check_node_modules(root, node_spec, scope_tc))
            self.assertIsNone(check_shell_resources(root))

    def test_gitengine_fetch_repairs_wrong_version_binary_with_warm_markers(self):
        taskfile = (REPO_ROOT / "Taskfile.yml").read_text(encoding="utf-8")
        marker = "  gitengine:fetch:\n"
        start = taskfile.index(marker)
        block = taskfile[start:start + 400].split("\n\n", 1)[0]
        self.assertNotIn("sources:", block)
        self.assertNotIn("generates:", block)

        with tempfile.TemporaryDirectory(prefix="gitengine-repair-") as tmp:
            root = Path(tmp)
            archive_src = root / "archive-src"
            _write_executable(archive_src / "libexec" / "git-core" / "git", "#!/bin/sh\necho 'git version 2.56.1'\n")
            _write_executable(archive_src / "libexec" / "git-core" / "git-lfs", "#!/bin/sh\necho 'git-lfs/3.8.1'\n")
            _write_executable(archive_src / "libexec" / "git-core" / "git-remote-http", "#!/bin/sh\nexit 0\n")
            _write_executable(archive_src / "bin" / "git", "#!/bin/sh\necho 'git version 2.56.1'\n")
            archive = root / "fixture.tar.gz"
            with tarfile.open(archive, "w:gz") as tar:
                tar.add(archive_src / "libexec", arcname="libexec")
                tar.add(archive_src / "bin", arcname="bin")
            archive_sha = hashlib.sha256(archive.read_bytes()).hexdigest()

            pin = root / "pin.yaml"
            pin.write_text(
                'git_version: "2.56.1"\n'
                'lfs_version: "3.8.1"\n'
                'platforms:\n'
                '  linux-amd64:\n'
                '    url: "https://example.invalid/git.tar.gz"\n'
                '    build: "test.1"\n'
                '    reported_version: "2.56.1"\n'
                f'    sha256: "{archive_sha}"\n'
                '    git: "bin/git"\n'
                '    lfs: "bin/git-lfs"\n'
                '    exec_path: "libexec/git-core"\n',
                encoding="utf-8",
            )
            dest = root / "staged"
            # Pre-stage warm VERSION and ARCHIVE_SHA256 markers with a WRONG-VERSION git executable.
            (dest / "libexec" / "git-core").mkdir(parents=True)
            (dest / "VERSION").write_text("2.56.1\n", encoding="utf-8")
            (dest / "ARCHIVE_SHA256").write_text(f"{archive_sha}\n", encoding="utf-8")
            _write_executable(dest / "bin" / "git", "#!/bin/sh\necho 'git version 2.0.0'\n")
            _write_executable(dest / "bin" / "git-lfs", "#!/bin/sh\necho 'git-lfs/3.8.1'\n")

            env = {**os.environ, "GITENGINE_PIN": str(pin), "GITENGINE_DEST": str(dest),
                   "GITENGINE_TARGET": "x86_64-unknown-linux-gnu"}
            # Canonical --verify rejects the wrong-version binary.
            bad = subprocess.run(["bash", str(SCRIPTS / "gitengine-fetch.sh"), "--verify"],
                                 env=env, capture_output=True, text=True)
            self.assertNotEqual(bad.returncode, 0)
            self.assertIn("2.0.0", bad.stderr)

            # Running gitengine-fetch.sh --archive repairs the wrong-version binary despite warm markers.
            repaired = subprocess.run(["bash", str(SCRIPTS / "gitengine-fetch.sh"), "--archive", str(archive)],
                                      env=env, capture_output=True, text=True)
            self.assertEqual(repaired.returncode, 0, repaired.stderr)
            self.assertIn("re-staging", repaired.stderr)

            # Canonical --verify now passes.
            ok = subprocess.run(["bash", str(SCRIPTS / "gitengine-fetch.sh"), "--verify"],
                                env=env, capture_output=True, text=True)
            self.assertEqual(ok.returncode, 0, ok.stderr)


class WorktreeInputAdmissionTests(BatchFixture):
    def setUp(self):
        super().setUp()
        _copy_gitengine_verifier_and_pin(self.repo)
        self.catalog["worktree_inputs"] = {
            "gitengine": {
                "go_recipes": True,
                "targets": {"den:harness:test": []},
            },
            "node_modules": {
                "consumers": {
                    "den:harness:test": {"bins": ["vite", "playwright"]},
                },
            },
            "shell_resources": {
                "targets": {"unit": []},
            },
        }
        self.catalog["groups"]["grouped-inputs"] = ["build", "den:harness:test"]
        self.save_catalog()
        self.git("add", "scripts/verification-plan.json", "scripts/gitengine-fetch.sh",
                 "lycaon/config/gitengine/pin.yaml")
        self.git("-c", "user.name=Verification fixture", "-c", "user.email=fixture@example.invalid",
                 "commit", "-qm", "Declare fixture worktree inputs")

    def _queue_entries(self):
        return [p.name for p in self.queue.root.iterdir() if p.name not in {"queue.lock", "paused.json"}]

    def test_direct_grouped_and_background_refuse_missing_inputs_without_ticket_or_child(self):
        for prefix in ((), ("--background",)):
            output = self.collect(self.start(*prefix, "test:digest", "--", "./good"), code=2)
            self.assertIn(GITENGINE_REPAIR, output)
            self.assertIn("No verification was queued", output)
            self.assertEqual(self._queue_entries(), [])
            self.assertFalse(self.calls.exists())

            output = self.collect(self.start(*prefix, "grouped-inputs"), code=2)
            self.assertIn(GITENGINE_REPAIR, output)
            self.assertIn(NODE_MODULES_REPAIR, output)
            self.assertIn("No verification was queued", output)
            self.assertEqual(self._queue_entries(), [])
            self.assertFalse(self.calls.exists())

            output = self.collect(self.start(*prefix, "unit"), code=2)
            self.assertIn(SHELL_RESOURCES_REPAIR, output)
            self.assertIn("No verification was queued", output)
            self.assertEqual(self._queue_entries(), [])
            self.assertFalse(self.calls.exists())

    def test_unrelated_and_bundle_producer_consumer_admission(self):
        # den:bundle produces gitengine/notices itself, but consumes frontend dependencies (tsc, vite) at entry.
        self.catalog["tasks"]["den:bundle"] = ["den:bundle"]
        self.catalog["worktree_inputs"]["node_modules"]["consumers"]["den:bundle"] = {"bins": ["tsc", "vite"]}
        self.save_catalog()
        self.git("add", "scripts/verification-plan.json")
        self.git("-c", "user.name=Verification fixture", "-c", "user.email=fixture@example.invalid",
                 "commit", "-qm", "Add den:bundle frontend consumer declaration")
        # Without frontend dependencies, den:bundle is refused before queueing.
        output = self.collect(self.start("den:bundle"), code=2)
        self.assertIn(NODE_MODULES_REPAIR, output)
        self.assertNotIn(GITENGINE_REPAIR, output)
        self.assertNotIn(SHELL_RESOURCES_REPAIR, output)
        self.assertIn("No verification was queued", output)
        self.assertEqual(self._queue_entries(), [])
        self.assertFalse(self.calls.exists())

        # With frontend installed (and gitengine/notices still absent), den:bundle and unrelated scopes pass admission.
        _stage_usable_node_modules(self.repo, tools=("tsc", "vite"))
        self.queue.resume()
        self.collect(self.start("build"), code=0)
        self.collect(self.start("lint"), code=0)
        self.collect(self.start("den:bundle"), code=0)
        records = [json.loads(line) for line in self.calls.read_text().splitlines()]
        self.assertTrue(any(r.get("name") == "build" for r in records))
        self.assertTrue(any(r.get("name") == "lint" for r in records))
        self.assertTrue(any(r.get("name") == "den:bundle" for r in records))

    def test_deletion_after_admission_fails_in_snapshot_without_child_execution(self):
        base = _stage_usable_gitengine(self.repo)
        # Queue is paused by BatchFixture.setUp; submit while gitengine is usable, then delete before resume.
        queued = self.start("test:digest", "--", "./good")
        self.queued(1)
        shutil.rmtree(base)
        self.queue.resume()

        queued_output = self.collect(queued, code=2)
        self.assertIn(GITENGINE_REPAIR, queued_output)
        records = self.records()
        self.assertFalse(any("packages" in r for r in records), f"unexpected digest child calls: {records}")

    def test_root_notice_fallback_with_empty_tauri_notice_survives_snapshot_capture(self):
        # Both notices paths are gitignored in the real repo; root-only valid notice with an
        # empty Tauri file must pass admission, stage into the snapshot, and execute cleanly.
        (self.repo / ".gitignore").write_text(
            ".task/\n.bin/\nTHIRD-PARTY-NOTICES.md\nlycaon-den/src-tauri/THIRD-PARTY-NOTICES.md\n",
            encoding="utf-8",
        )
        self.git("add", ".gitignore")
        self.git("-c", "user.name=Verification fixture", "-c", "user.email=fixture@example.invalid",
                 "commit", "-qm", "Ignore notice paths like live repo")
        tauri_notices = self.repo / "lycaon-den" / "src-tauri" / "THIRD-PARTY-NOTICES.md"
        tauri_notices.parent.mkdir(parents=True, exist_ok=True)
        tauri_notices.write_text("", encoding="utf-8")
        (self.repo / "THIRD-PARTY-NOTICES.md").write_text("# Root notices\n", encoding="utf-8")
        self.queue.resume()
        self.collect(self.start("unit"), code=0)
        self.assertTrue(any(r.get("name") == "unit" for r in self.records()))


if __name__ == "__main__":
    unittest.main()
