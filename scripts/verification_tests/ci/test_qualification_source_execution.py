"""Selected candidates retain source identity and share one qualification executor."""
import io
import json
import subprocess
import sys
from pathlib import Path
import tempfile
import unittest
import zipfile
from unittest.mock import patch

from ci_policy import qualification_receipt as receipt
from ci_policy import qualification_source as source

SOURCE = "a" * 40
CONTROLLER = "b" * 40
TREE = "c" * 40
ENVIRONMENT = dict(GITHUB_REPOSITORY="owner/repo", GITHUB_EVENT_NAME="workflow_dispatch",
                   GITHUB_REF="refs/heads/main", GITHUB_WORKFLOW_SHA=CONTROLLER, GITHUB_SHA=CONTROLLER,
                   GITHUB_RUN_ID="42", GITHUB_RUN_ATTEMPT="2", QUALIFICATION_SOURCE=SOURCE, PREPARATION_RUN_ID="77")


def selection():
    return dict(version=1, repository="owner/repo", event="workflow_dispatch", source_sha=SOURCE,
                source_tree=TREE, controller_sha=CONTROLLER, run_id=42, run_attempt=2)


class QualificationSourceTests(unittest.TestCase):
    def choose(self, environment, ancestor=0, head=CONTROLLER):
        with patch.object(source, "commit", side_effect=lambda value: value), \
                patch.object(source, "api", return_value={"object": {"sha": CONTROLLER}}), \
                patch.object(source.subprocess, "check_output", side_effect=[head, TREE]), \
                patch.object(source.subprocess, "run") as command:
            command.return_value.returncode = ancestor
            result = source.select(environment)
            command.assert_any_call(["git", "merge-base", "--is-ancestor", result["source_sha"], CONTROLLER],
                                    cwd=source.ROOT)
            return result

    def test_manual_request_keeps_the_selected_source_after_main_advances(self):
        result = self.choose(ENVIRONMENT)
        self.assertEqual(result, selection())

    def test_custody_only_executes_the_bound_main_tree(self):
        for change, ancestor in [({}, 0), ({"source_tree": SOURCE}, 0), ({"controller_sha": SOURCE}, 0), ({}, 1)]:
            env = dict(ENVIRONMENT, QUALIFICATION_RECORD=json.dumps(selection() | change))
            with self.subTest(change=change, ancestor=ancestor), patch.object(source.subprocess, "run") as run, \
                    patch.object(source.subprocess, "check_output", return_value=TREE):
                run.return_value.returncode = ancestor
                if change or ancestor:
                    with self.assertRaises(ValueError):
                        source.checkout_bound_source(env)
                    self.assertFalse(any("checkout" in c.args[0] for c in run.call_args_list))
                else:
                    source.checkout_bound_source(env)
                    run.assert_any_call(["git", "merge-base", "--is-ancestor", SOURCE, "refs/remotes/origin/main"],
                                        cwd=source.ROOT)
                    run.assert_called_with(["git", "checkout", "--detach", SOURCE], cwd=source.ROOT, check=True)

    def test_default_source_and_commit_identity(self):
        self.assertEqual(self.choose({**ENVIRONMENT, "QUALIFICATION_SOURCE": ""})["source_sha"], CONTROLLER)
        with patch.object(source.subprocess, "check_output", return_value=SOURCE + "\n") as git:
            self.assertEqual(source.commit(SOURCE), SOURCE)
        git.assert_called_once_with(["git", "rev-parse", "--verify", SOURCE + "^{commit}"], cwd=source.ROOT, text=True)
        with patch.object(source.subprocess, "run") as git:
            source.require_compatible_tooling(SOURCE, SOURCE)
        git.assert_not_called()

    def test_source_command_emits_only_the_bound_identity(self):
        with tempfile.TemporaryDirectory() as directory:
            output, summary = Path(directory) / "output", Path(directory) / "summary"
            with patch.dict(source.os.environ, GITHUB_OUTPUT=str(output), GITHUB_STEP_SUMMARY=str(summary)), \
                    patch.object(source, "select", return_value=selection()):
                self.assertEqual(source.main(), 0)
            rows = dict(line.split("=", 1) for line in output.read_text().splitlines())
            self.assertEqual(set(rows), {"source-sha", "record"})
            self.assertEqual(json.loads(rows["record"]), selection())
            self.assertEqual(rows["source-sha"], SOURCE)
            self.assertIn(CONTROLLER, summary.read_text())

    def test_selection_rejects_foreign_controllers_and_sources_outside_main(self):
        for environment in ({**ENVIRONMENT, "GITHUB_REF": "refs/heads/feature"},
                            {**ENVIRONMENT, "GITHUB_EVENT_NAME": "pull_request"},
                            {**ENVIRONMENT, "GITHUB_EVENT_NAME": "push"}):
            with self.subTest(environment=environment), self.assertRaises(ValueError):
                source.select(environment)
        with self.assertRaisesRegex(ValueError, "ancestor"):
            self.choose(ENVIRONMENT, ancestor=1)
        with self.assertRaisesRegex(ValueError, "controller checkout"):
            self.choose(ENVIRONMENT, head=SOURCE)
        for value in ("main", SOURCE[:12], "-x", None):
            with self.subTest(value=value), patch.object(source.subprocess, "check_output") as git, \
                    self.assertRaises(ValueError):
                source.commit(value)
            git.assert_not_called()

    def test_incompatible_tooling_refuses_before_candidate_execution(self):
        for code in (1, 128):
            result = subprocess.CompletedProcess([], code)
            with self.subTest(code=code), patch.object(source.subprocess, "run", return_value=result) as run:
                with self.assertRaises((ValueError, subprocess.CalledProcessError)):
                    source.require_compatible_tooling(SOURCE, CONTROLLER)
                self.assertEqual(run.call_args.args[0], ["git", "diff", "--quiet", SOURCE, CONTROLLER, "--",
                                                       ".github", "scripts", "task", "Taskfile.yml"])
        with patch.object(source.subprocess, "run", return_value=subprocess.CompletedProcess([], 0)):
            source.require_compatible_tooling(SOURCE, CONTROLLER)
        with patch.object(source, "require_compatible_tooling", side_effect=ValueError("tooling differs")) as check:
            with self.assertRaisesRegex(ValueError, "tooling differs"):
                self.choose(ENVIRONMENT)
            check.assert_called_once_with(SOURCE, CONTROLLER)

    def test_checkout_source_enforces_main_ancestry_tooling_tree_and_pr_binding(self):
        base = dict(GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_REF="refs/heads/main",
                    GITHUB_WORKFLOW_SHA=CONTROLLER, GITHUB_SHA=CONTROLLER,
                    SOURCE_SHA=SOURCE, SOURCE_TREE=TREE)
        with patch.object(source, "commit", side_effect=lambda value: value), \
                patch.object(source.subprocess, "check_output", side_effect=[CONTROLLER, TREE]), \
                patch.object(source.subprocess, "run") as run:
            run.return_value.returncode = 0
            self.assertEqual(source.checkout_source(base), 0)
            run.assert_any_call(["git", "merge-base", "--is-ancestor", SOURCE, "refs/remotes/origin/main"],
                                cwd=source.ROOT)
            run.assert_called_with(["git", "checkout", "--detach", SOURCE], cwd=source.ROOT, check=True)

        # Rejects non-ancestor on main before checkout.
        with patch.object(source, "commit", side_effect=lambda value: value), \
                patch.object(source.subprocess, "check_output", return_value=CONTROLLER), \
                patch.object(source.subprocess, "run") as run, self.assertRaisesRegex(ValueError, "ancestor"):
            run.return_value.returncode = 1
            source.checkout_source(base)
        self.assertFalse(any("checkout" in call.args[0] for call in run.call_args_list))

        # Rejects mismatched or empty source tree before checkout.
        for bad_tree in (SOURCE, "", "not-a-sha"):
            with self.subTest(bad_tree=bad_tree), \
                    patch.object(source, "commit", side_effect=lambda value: value), \
                    patch.object(source.subprocess, "check_output", side_effect=[CONTROLLER, TREE]), \
                    patch.object(source.subprocess, "run") as run, self.assertRaisesRegex(ValueError, "source tree"):
                run.return_value.returncode = 0
                source.checkout_source({**base, "SOURCE_TREE": bad_tree})
            self.assertFalse(any("checkout" in call.args[0] for call in run.call_args_list))

        # Pull request stays pinned to event SHA without main ancestry check.
        pr_env = {**base, "GITHUB_EVENT_NAME": "pull_request", "GITHUB_REF": "refs/pull/42/merge",
                  "GITHUB_SHA": SOURCE}
        with patch.object(source, "commit", side_effect=lambda value: value), \
                patch.object(source.subprocess, "check_output", side_effect=[CONTROLLER, TREE]), \
                patch.object(source.subprocess, "run") as run:
            run.return_value.returncode = 0
            self.assertEqual(source.checkout_source(pr_env), 0)
            run.assert_called_with(["git", "checkout", "--detach", SOURCE], cwd=source.ROOT, check=True)
        with patch.object(source, "commit", side_effect=lambda value: value), \
                patch.object(source.subprocess, "check_output", return_value=CONTROLLER), \
                self.assertRaisesRegex(ValueError, "pull request source"):
            source.checkout_source({**pr_env, "GITHUB_SHA": CONTROLLER})

        # Non-main branch rehearsal checks tooling compatibility and supports --target worktree.
        branch_env = {**base, "GITHUB_REF": "refs/heads/rehearsal"}
        with patch.object(source, "commit", side_effect=lambda value: value), \
                patch.object(source.subprocess, "check_output", side_effect=[CONTROLLER, TREE]), \
                patch.object(source.subprocess, "run") as run:
            run.return_value.returncode = 0
            self.assertEqual(source.checkout_source(branch_env, ["--target", "/tmp/app-src"]), 0)
            run.assert_called_with(["git", "worktree", "add", "--detach", "/tmp/app-src", SOURCE],
                                   cwd=source.ROOT, check=True)

        # --controller-head and --allow-tooling-drift work for release classify / installed rehearsal.
        with patch.object(source, "commit", side_effect=lambda value: value), \
                patch.object(source.subprocess, "check_output", side_effect=[CONTROLLER, TREE]), \
                patch.object(source.subprocess, "run") as run:
            run.return_value.returncode = 0
            self.assertEqual(source.checkout_source(base, ["--controller-head", "--allow-tooling-drift"]), 0)
            self.assertFalse(any("diff" in call.args[0] for call in run.call_args_list))

        with self.assertRaisesRegex(ValueError, "unknown checkout-source"):
            source.checkout_source(base, ["--bogus"])

    def test_cli_routes_checkout_checkout_source_and_default(self):
        with patch.object(source, "checkout_bound_source", return_value=0) as bound, \
                patch.object(source, "checkout_source", return_value=0) as checked, \
                patch.object(source, "checkout_controller", return_value=0) as ctrl_chk, \
                patch.object(source, "write_release_controller", return_value=0) as release_ctrl, \
                patch.object(source, "write_probe_controller", return_value=0) as probe_ctrl, \
                patch.object(source, "main", return_value=0) as default:
            self.assertEqual(source.cli(["checkout"]), 0)
            self.assertEqual(source.cli(["checkout-source", "--allow-tooling-drift"]), 0)
            self.assertEqual(source.cli(["checkout-controller", "--target", ".release-controller"]), 0)
            self.assertEqual(source.cli(["release-controller"]), 0)
            self.assertEqual(source.cli(["probe-controller"]), 0)
            self.assertEqual(source.cli([]), 0)
        bound.assert_called_once()
        checked.assert_called_once_with(source.os.environ, ["--allow-tooling-drift"])
        ctrl_chk.assert_called_once_with(source.os.environ, ["--target", ".release-controller"])
        release_ctrl.assert_called_once()
        probe_ctrl.assert_called_once()
        default.assert_called_once()


class ReleaseControllerOperationalTests(unittest.TestCase):
    def _git(self, cwd, *args):
        return subprocess.check_output(["git", *args], cwd=cwd, text=True).strip()

    def _commit(self, cwd, message):
        subprocess.run(["git", "add", "."], cwd=cwd, check=True)
        subprocess.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test",
                        "commit", "-qm", message], cwd=cwd, check=True)
        return self._git(cwd, "rev-parse", "HEAD")

    def _pubkey(self, byte):
        import base64
        body = base64.b64encode(b"Ed" + bytes([byte]) * 40).decode("ascii")
        return base64.b64encode(f"untrusted comment: key {byte}\n{body}\n".encode("ascii")).decode("ascii")

    def _registry(self, signing_gen, keys):
        rows = []
        for idx, (pub, feed) in enumerate(keys, 1):
            is_last = idx == len(keys)
            rows.append({
                "generation": idx,
                "public_key": pub,
                "feed_public_key": feed,
                "successor": None if is_last else idx + 1,
                "bridge_version": None if is_last else f"{idx}.9.0",
            })
        return {"schema_version": 1, "signing_generation": signing_gen, "embedded_generation": signing_gen, "generations": rows}

    def test_release_controller_binding_covers_tag_push_historical_tag_and_dry_run(self):
        with tempfile.TemporaryDirectory() as directory:
            repo = Path(directory) / "repo"
            repo.mkdir()
            subprocess.run(["git", "init", "-q", "-b", "main"], cwd=repo, check=True)
            (repo / "VERSION").write_text("1.0.0\n")
            historical = self._commit(repo, "Historical release v1.0.0")
            historical_tree = self._git(repo, "rev-parse", f"{historical}^{{tree}}")

            (repo / "VERSION").write_text("1.1.0\n")
            main_tip = self._commit(repo, "Advance main controller")
            main_tree = self._git(repo, "rev-parse", f"{main_tip}^{{tree}}")

            subprocess.run(["git", "checkout", "-q", "-b", "feature", historical], cwd=repo, check=True)
            (repo / "VERSION").write_text("1.0.1-dev.1\n")
            feature = self._commit(repo, "Divergent feature branch")
            feature_tree = self._git(repo, "rev-parse", f"{feature}^{{tree}}")

            subprocess.run(["git", "checkout", "-q", "main"], cwd=repo, check=True)
            output = Path(directory) / "github_output"

            with patch.object(source, "ROOT", repo):
                # 1. Tag push v1.0.0: github.workflow_sha is the tagged commit, controller must bind main_tip.
                tag_env = dict(GITHUB_EVENT_NAME="push", GITHUB_REF="refs/tags/v1.0.0",
                               GITHUB_WORKFLOW_SHA=historical, SOURCE_SHA=historical, PUBLISH="true",
                               GITHUB_OUTPUT=str(output))
                self.assertEqual(source.write_release_controller(tag_env), 0)
                rows = dict(line.split("=", 1) for line in output.read_text().splitlines())
                self.assertEqual(rows, {
                    "controller_sha": main_tip, "source_sha": historical,
                    "source_tree": historical_tree, "publish": "true",
                })

                # 2. Selected historical tag dispatched on main: controller binds main_tip, source is historical.
                hist = source.select_release_controller(dict(
                    GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_REF="refs/heads/main",
                    GITHUB_WORKFLOW_SHA=main_tip, SOURCE_SHA=historical, PUBLISH="true"))
                self.assertEqual(hist["controller_sha"], main_tip)
                self.assertEqual((hist["source_sha"], hist["source_tree"]), (historical, historical_tree))

                # 3. Main dry run: controller and source both bind main_tip, publish is False.
                dry_main = source.select_release_controller(dict(
                    GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_REF="refs/heads/main",
                    GITHUB_WORKFLOW_SHA=main_tip, SOURCE_SHA=main_tip, PUBLISH="false"))
                self.assertEqual(dry_main, {
                    "controller_sha": main_tip, "source_sha": main_tip,
                    "source_tree": main_tree, "publish": False,
                })

                # 4. Feature-branch dry run in release.yml is refused so non-main rehearsals cannot reach
                # release-signing / release-publication credentials (they use release-rehearsal.yml instead).
                with self.assertRaisesRegex(ValueError, "admitted main"):
                    source.select_release_controller(dict(
                        GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_REF="refs/heads/feature",
                        GITHUB_WORKFLOW_SHA=feature, SOURCE_SHA=feature, PUBLISH="false"))

                # 5. Divergent non-main source is refused on publishing or main-ref runs.
                for env in (
                    dict(GITHUB_EVENT_NAME="push", GITHUB_REF="refs/tags/v1.0.1",
                         GITHUB_WORKFLOW_SHA=feature, SOURCE_SHA=feature, PUBLISH="true"),
                    dict(GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_REF="refs/heads/main",
                         GITHUB_WORKFLOW_SHA=main_tip, SOURCE_SHA=feature, PUBLISH="false"),
                ):
                    with self.subTest(env=env), self.assertRaisesRegex(ValueError, "ancestor"):
                        source.select_release_controller(env)

    def test_probe_controller_binds_immutable_main_for_dispatch_and_workflow_call(self):
        with tempfile.TemporaryDirectory() as directory:
            repo = Path(directory) / "repo"
            repo.mkdir()
            subprocess.run(["git", "init", "-q", "-b", "main"], cwd=repo, check=True)
            (repo / "VERSION").write_text("1.0.0\n")
            historical = self._commit(repo, "Historical v1.0.0")
            (repo / "VERSION").write_text("1.1.0\n")
            main_tip = self._commit(repo, "Main tip")
            subprocess.run(["git", "update-ref", "refs/remotes/origin/main", main_tip], cwd=repo, check=True)
            subprocess.run(["git", "checkout", "-q", "-b", "feature", historical], cwd=repo, check=True)
            (repo / "VERSION").write_text("1.0.1-dev.1\n")
            feature = self._commit(repo, "Feature branch")
            subprocess.run(["git", "checkout", "-q", "main"], cwd=repo, check=True)
            output = Path(directory) / "probe_output"

            with patch.object(source, "ROOT", repo):
                # Standalone workflow_dispatch on main succeeds and binds immutable main_tip.
                dispatch_main = dict(GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_REF="refs/heads/main",
                                     GITHUB_WORKFLOW_SHA=main_tip, GITHUB_SHA=main_tip, GITHUB_OUTPUT=str(output))
                self.assertEqual(source.write_probe_controller(dispatch_main), 0)
                rows = dict(line.split("=", 1) for line in output.read_text().splitlines())
                self.assertEqual(rows, {"controller_sha": main_tip, "source_sha": main_tip})

                # Standalone workflow_dispatch on non-main branch is refused before any probe job runs.
                with self.assertRaisesRegex(ValueError, "refs/heads/main"):
                    source.select_probe_controller(dict(
                        GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_REF="refs/heads/feature",
                        GITHUB_WORKFLOW_SHA=feature, GITHUB_SHA=feature))

                # Reusable workflow_call from release/qualification with bound main controller and historical source succeeds.
                called = source.select_probe_controller(dict(
                    GITHUB_EVENT_NAME="push", GITHUB_REF="refs/tags/v1.0.0",
                    CONTROLLER_SHA=main_tip, SOURCE_SHA=historical))
                self.assertEqual(called, {"controller_sha": main_tip, "source_sha": historical})

                # Reusable workflow_call with non-main source is refused.
                with self.assertRaisesRegex(ValueError, "ancestor"):
                    source.select_probe_controller(dict(
                        GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_REF="refs/heads/main",
                        CONTROLLER_SHA=main_tip, SOURCE_SHA=feature))

                # Reusable workflow_call with non-main controller is refused.
                with self.assertRaisesRegex(ValueError, "ancestor"):
                    source.select_probe_controller(dict(
                        GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_REF="refs/heads/feature",
                        CONTROLLER_SHA=feature, SOURCE_SHA=feature))

                # checkout_controller detaches to main ancestor and supports --target, while refusing non-main commits.
                target_dir = Path(directory) / "ctrl-worktree"
                self.assertEqual(source.checkout_controller({"CONTROLLER_SHA": historical}, ["--target", str(target_dir)]), 0)
                self.assertEqual(self._git(target_dir, "rev-parse", "HEAD"), historical)
                self.assertEqual(source.checkout_controller({"CONTROLLER_SHA": historical}), 0)
                self.assertEqual(self._git(repo, "rev-parse", "HEAD"), historical)
                subprocess.run(["git", "checkout", "-q", "main"], cwd=repo, check=True)
                with self.assertRaisesRegex(ValueError, "ancestor"):
                    source.checkout_controller({"CONTROLLER_SHA": feature})
                with self.assertRaisesRegex(ValueError, "unknown checkout-controller"):
                    source.checkout_controller({"CONTROLLER_SHA": main_tip}, ["--bogus"])

    def test_packaging_from_divergent_controller_preserves_candidate_version_keys_and_digest(self):
        import os
        import shutil
        import release_preparation as preparation

        real_root = source.ROOT
        key1_pub, key1_feed = self._pubkey(1), self._pubkey(2)
        key2_pub, key2_feed = self._pubkey(3), self._pubkey(4)

        with tempfile.TemporaryDirectory() as directory:
            repo = Path(directory) / "repo"
            (repo / "scripts").mkdir(parents=True)
            (repo / "packaging/linux").mkdir(parents=True)
            (repo / "lycaon-den/src-tauri").mkdir(parents=True)
            for script_name in ("sync-den-versions.sh", "release-metadata.py", "release_semver.py", "update_keys.py"):
                shutil.copy2(real_root / "scripts" / script_name, repo / "scripts" / script_name)
            shutil.copy2(
                real_root / "packaging/linux/support-matrix.json",
                repo / "packaging/linux/support-matrix.json",
            )

            subprocess.run(["git", "init", "-q", "-b", "main"], cwd=repo, check=True)
            # Candidate commit H: v1.0.0, build 10, generation 1 key.
            (repo / "VERSION").write_text("1.0.0\n")
            (repo / "RELEASE_BUILD").write_text("10\n")
            (repo / "packaging/update-keys.json").write_text(json.dumps(self._registry(1, [(key1_pub, key1_feed)])))
            (repo / "lycaon-den/package.json").write_text(json.dumps({"name": "den", "version": "0.0.0"}) + "\n")
            (repo / "lycaon-den/src-tauri/tauri.conf.json").write_text(
                json.dumps({"version": "0.0.0", "bundle": {"macOS": {"bundleVersion": "0"}}}) + "\n")
            (repo / "lycaon-den/src-tauri/Cargo.toml").write_text('[package]\nname = "painted-wolf-code"\nversion = "0.0.0"\n')
            (repo / "lycaon-den/src-tauri/Cargo.lock").write_text('[[package]]\nname = "painted-wolf-code"\nversion = "0.0.0"\n')
            (repo / "scripts/controller-marker.txt").write_text("candidate-v1\n")
            candidate = self._commit(repo, "Candidate v1.0.0")
            candidate_tree = self._git(repo, "rev-parse", f"{candidate}^{{tree}}")

            # Stamp prepared artifact at candidate H.
            prepared = Path(directory) / "prepared"
            prepared.mkdir()
            (prepared / "compiled.tar").write_bytes(b"candidate-compiled-bytes")
            previous = Path.cwd()
            os.chdir(repo)
            self.addCleanup(os.chdir, previous)
            stamp = preparation.stamp(prepared, "prepared-darwin-aarch64", "macos-app", candidate)

            # Controller commit M: v2.0.0, build 20, generation 2 key, updated controller tooling.
            (repo / "VERSION").write_text("2.0.0\n")
            (repo / "RELEASE_BUILD").write_text("20\n")
            (repo / "packaging/update-keys.json").write_text(
                json.dumps(self._registry(2, [(key1_pub, key1_feed), (key2_pub, key2_feed)])))
            (repo / "scripts/controller-marker.txt").write_text("trusted-controller-v2\n")
            controller = self._commit(repo, "Controller v2.0.0")
            self.assertNotEqual(controller, candidate)

            # 1. Custody verification from controller M validates candidate H's commit, tree, and exact digest.
            verified = preparation.verify(prepared, "prepared-darwin-aarch64", candidate, candidate_tree, stamp["digest"])
            self.assertEqual((verified["source_commit"], verified["source_tree"], verified["digest"]),
                             (candidate, candidate_tree, stamp["digest"]))
            with self.assertRaises(preparation.Refused):
                preparation.verify(prepared, "prepared-darwin-aarch64", controller,
                                   self._git(repo, "rev-parse", f"{controller}^{{tree}}"), stamp["digest"])

            # 2. Restore only admitted candidate metadata onto controller M and run controller packaging tools.
            subprocess.run(["git", "checkout", candidate, "--", "VERSION", "RELEASE_BUILD", "packaging/update-keys.json"],
                           cwd=repo, check=True)
            subprocess.run(["bash", str(repo / "scripts/sync-den-versions.sh")], cwd=repo, check=True, capture_output=True)
            updater_cfg = json.loads(subprocess.check_output(
                [sys.executable, str(repo / "scripts/update_keys.py")], cwd=repo, text=True))

            # 3. Verify operational outputs reflect candidate version/build/keys while controller scripts stay intact.
            self.assertEqual(json.loads((repo / "lycaon-den/package.json").read_text())["version"], "1.0.0")
            tauri = json.loads((repo / "lycaon-den/src-tauri/tauri.conf.json").read_text())
            self.assertEqual(tauri["version"], "1.0.0")
            self.assertEqual(tauri["bundle"]["macOS"]["bundleVersion"], "10")
            self.assertEqual(updater_cfg["plugins"]["updater"]["pubkey"], key1_pub)
            self.assertEqual((repo / "scripts/controller-marker.txt").read_text(), "trusted-controller-v2\n")


class QualificationReceiptTests(unittest.TestCase):
    def test_only_a_complete_dispatch_attempt_produces_a_receipt(self):
        results = {name: {"result": "success"} for name in receipt.CHECKS}
        completed = receipt.complete(selection(), results, ENVIRONMENT)
        self.assertEqual(completed["source_sha"], SOURCE)
        self.assertEqual(completed["controller_sha"], CONTROLLER)
        self.assertEqual(completed["preparation_run_id"], 77)
        self.assertEqual(completed["nightly_run_id"], 42)
        for changed in ({"event": "push"}, {"run_attempt": 3}, {"source_sha": "main"},
                        {"controller_sha": SOURCE}, {"repository": "foreign/repo"}, {"version": True}):
            with self.subTest(changed=changed), self.assertRaises(ValueError):
                receipt.complete({**selection(), **changed}, results, ENVIRONMENT)
        for name in receipt.CHECKS:
            for status in ("failure", "cancelled", "skipped"):
                with self.subTest(name=name, status=status), self.assertRaises(ValueError):
                    receipt.complete(selection(), {**results, name: {"result": status}}, ENVIRONMENT)
        for malformed in ({}, {**results, "other": {"result": "success"}}):
            with self.assertRaises(ValueError):
                receipt.complete(selection(), malformed, ENVIRONMENT)

    def test_reused_nightly_requires_an_intentional_skip_with_a_distinct_run(self):
        results = dict.fromkeys(receipt.CHECKS, {"result": "success"})
        reused = {**ENVIRONMENT, "NIGHTLY_RUN_ID": "99"}
        with self.assertRaises(ValueError):
            receipt.complete(selection(), results, reused)
        skipped = {**results, "verification": {"result": "skipped"}}
        with self.assertRaises(ValueError):
            receipt.complete(selection(), skipped, ENVIRONMENT)
        complete = receipt.complete(selection(), skipped, reused)
        self.assertEqual(complete["nightly_run_id"], 99)
        self.assertEqual(complete["checks"]["verification"], "skipped")

    def test_failed_job_rerun_binds_retained_selection_to_the_completed_attempt(self):
        results = {name: {"result": "success"} for name in receipt.CHECKS}
        completed = receipt.complete({**selection(), "run_attempt": 1}, results, ENVIRONMENT)
        self.assertEqual(completed["run_attempt"], 2)
        self.assertEqual(completed["source_sha"], SOURCE)
        for changed in ({"run_id": 7}, {"controller_sha": SOURCE}, {"run_attempt": 3}):
            with self.subTest(changed=changed), self.assertRaises(ValueError):
                receipt.complete({**selection(), **changed}, results, ENVIRONMENT)

    def test_receipt_binds_source_controller_repository_and_attempt(self):
        results = {name: {"result": "success"} for name in receipt.CHECKS}
        completed = receipt.complete(selection(), results, ENVIRONMENT)
        run = dict(id=42, run_attempt=2, head_sha=CONTROLLER, event="workflow_dispatch")
        self.assertTrue(receipt.matches(completed, "owner/repo", SOURCE, run))
        for changed in ({"source_sha": CONTROLLER}, {"controller_sha": SOURCE}, {"run_id": 7},
                        {"run_attempt": 1}, {"repository": "foreign/repo"}, {"event": "push"}, {"checks": {}}):
            with self.subTest(changed=changed):
                self.assertFalse(receipt.matches({**completed, **changed}, "owner/repo", SOURCE, run))

    def test_archive_parsing_is_bounded_and_does_not_extract_paths(self):
        for name, payload, valid in [("qualification-source.json", json.dumps(selection()), True),
                                     ("../qualification-source.json", "{}", False),
                                     ("qualification-source.json", "x" * (receipt.MAX_BYTES + 1), False)]:
            data = io.BytesIO()
            with zipfile.ZipFile(data, "w", zipfile.ZIP_DEFLATED) as archive:
                archive.writestr(name, payload)
            with self.subTest(name=name, valid=valid):
                if valid:
                    self.assertEqual(receipt.decode(data.getvalue()), selection())
                else:
                    with self.assertRaises(ValueError):
                        receipt.decode(data.getvalue())

    def test_receipt_lookup_selects_only_one_unexpired_current_attempt(self):
        run = dict(id=42, run_attempt=2)
        selected = dict(id=7, name="qualification-source-2", expired=False, size_in_bytes=100)
        old = dict(id=6, name="qualification-source-1", expired=False, size_in_bytes=100)
        with patch.object(receipt, "pages", return_value=[old, selected]), \
                patch.object(receipt.subprocess, "check_output", return_value=b"archive") as download, \
                patch.object(receipt, "decode", return_value=selection()):
            self.assertEqual(receipt.from_run("owner/repo", run), selection())
            download.assert_called_once_with(["gh", "api", "repos/owner/repo/actions/artifacts/7/zip"])
        for rows in ([old], [{**selected, "expired": True}]):
            with patch.object(receipt, "pages", return_value=rows), \
                    patch.object(receipt.subprocess, "check_output") as download:
                self.assertIsNone(receipt.from_run("owner/repo", run))
                download.assert_not_called()
        for rows in ([selected, selected], [{**selected, "size_in_bytes": receipt.MAX_BYTES + 1}]):
            with patch.object(receipt, "pages", return_value=rows), \
                    patch.object(receipt.subprocess, "check_output") as download, self.assertRaises(ValueError):
                receipt.from_run("owner/repo", run)
            download.assert_not_called()

    def test_aggregate_lookup_requires_a_unique_success_on_the_completed_attempt(self):
        run = dict(id=42, run_attempt=2)
        good = dict(name="qualification", conclusion="success")
        for jobs, accepted in [([good], True), ([], False), ([good, good], False),
                               ([{**good, "conclusion": "skipped"}], False)]:
            with self.subTest(jobs=jobs), patch.object(receipt, "pages", return_value=jobs) as pages:
                self.assertEqual(receipt.aggregate_passed("owner/repo", run), accepted)
                pages.assert_called_once_with("repos/owner/repo/actions/runs/42/attempts/2/jobs", "jobs")
