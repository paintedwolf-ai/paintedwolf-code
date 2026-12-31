"""Behavior tests for invariant evidence reconciliation across binaries, shards, and failure modes."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
SCRIPTS = ROOT / "scripts"
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

from verification_lifecycle import invariant_evidence


def _suite_payload(suite, *, filtered=False, active_filters=None, exit_code=0, enrolled=False, shard="",
                   revision="abc123", selection="fast", outcome="passed", evaluated=True, violations=0, exemptions=()):
    fixture_status = "unknown"
    granularity = "none"
    if enrolled:
        granularity = "rule"
        if filtered:
            fixture_status = "partial"
        elif exit_code == 0 and evaluated:
            fixture_status = "verified"
        else:
            fixture_status = "unknown"
    filters = active_filters if active_filters is not None else ({"test.run": "^TestOnlyOne$"} if filtered else {})
    return {
        "schema_version": 1,
        "suite": suite,
        "package": f"github.com/lycaon/lycaon/test/contract/{suite}",
        "revision": revision,
        "selection": selection,
        "shard": shard,
        "filtered": filtered,
        "active_filters": filters,
        "exit_code": exit_code,
        "snibtest_enrollment_enforced": enrolled,
        "fixture_evidence_granularity": granularity,
        "fixture_evidence_status": fixture_status,
        "families": [
            {
                "name": f"{suite}-fam",
                "rules": [
                    {
                        "id": f"{suite}-fam/rule-a",
                        "name": "rule-a",
                        "evaluated": evaluated,
                        "outcome": outcome if evaluated else "not_evaluated",
                        "violation_count": violations,
                        "missing_anchor_count": 0,
                        "stale_exemption_count": 0,
                        "exemption_count": len(exemptions),
                        "exemption_keys": list(exemptions),
                    }
                ],
            }
        ],
    }


class InvariantEvidenceReconcileTests(unittest.TestCase):
    def test_full_unfiltered_both_binaries_verified_control(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(
                json.dumps(_suite_payload("invariants", enrolled=True, exemptions=("internal/x",)))
            )
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", enrolled=True)))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(report["overall_status"], "verified")
        self.assertEqual(report["overall_fixture_evidence"], "verified")
        self.assertEqual(report["totals"]["declared_rules"], 2)
        self.assertEqual(report["totals"]["evaluated_rules"], 2)
        self.assertEqual(report["totals"]["passed_rules"], 2)
        self.assertEqual(report["totals"]["exemptions"], 1)
        self.assertTrue(report["informational_only"])

    def test_violations_errors_and_nonzero_exit_report_failed_beside_passing_control(self):
        # Passing control first
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", revision="abc123")))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", revision="abc123")))
            control = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(control["overall_status"], "verified")
        self.assertEqual(control["overall_fixture_evidence"], "unknown")

        for label, kwargs in (
            ("violation", {"outcome": "violated", "violations": 2, "exit_code": 1}),
            ("rule_error", {"outcome": "error", "exit_code": 1}),
            ("nonzero_exit_only", {"outcome": "passed", "exit_code": 1}),
        ):
            with self.subTest(case=label):
                with tempfile.TemporaryDirectory() as tmp:
                    Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", revision="abc123", **kwargs)))
                    Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", revision="abc123")))
                    report = invariant_evidence.reconcile(tmp, revision="abc123")
                by_name = {s["suite"]: s for s in report["suites"]}
                self.assertEqual(by_name["invariants"]["status"], "failed")
                self.assertEqual(by_name["invariants"]["fixture_evidence_status"], "unknown")
                self.assertEqual(by_name["promptrender"]["status"], "verified")
                self.assertEqual(report["overall_status"], "failed")
                self.assertEqual(report["overall_fixture_evidence"], "unknown")
                if label == "rule_error":
                    self.assertEqual(report["totals"]["error_rules"], 1)
                    self.assertEqual(report["totals"]["violated_rules"], 0)
                elif label == "violation":
                    self.assertEqual(report["totals"]["violated_rules"], 1)

    def test_missing_revision_is_unknown_beside_revisioned_control(self):
        # Correctly revisioned control
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", revision="abc123")))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", revision="abc123")))
            control = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(control["overall_status"], "verified")
        self.assertFalse(control["suites"][0]["missing_revision"])

        # Missing revision must be unknown, never verified
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", revision="")))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", revision="abc123")))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        by_name = {s["suite"]: s for s in report["suites"]}
        self.assertTrue(by_name["invariants"]["missing_revision"])
        self.assertEqual(by_name["invariants"]["status"], "unknown")
        self.assertEqual(by_name["invariants"]["fixture_evidence_status"], "unknown")
        self.assertEqual(report["overall_status"], "unknown")

    def test_revision_mismatch_downgrades_suite_to_unknown(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants", revision="stale999")))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", revision="abc123")))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        by_name = {s["suite"]: s for s in report["suites"]}
        self.assertTrue(by_name["invariants"]["revision_mismatch"])
        self.assertEqual(by_name["invariants"]["status"], "unknown")
        self.assertEqual(report["overall_status"], "unknown")

    def test_partial_filtered_run_and_all_filter_flags_prevent_full_credit(self):
        for flag_name in ("test.run", "test.skip", "test.list", "test.fuzz"):
            with self.subTest(flag=flag_name):
                with tempfile.TemporaryDirectory() as tmp:
                    Path(tmp, "invariants.json").write_text(
                        json.dumps(_suite_payload("invariants", enrolled=True, filtered=True, active_filters={flag_name: "Foo"}))
                    )
                    Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", enrolled=True)))
                    report = invariant_evidence.reconcile(tmp, revision="abc123")
                self.assertEqual(report["overall_status"], "partial")
                self.assertEqual(report["overall_fixture_evidence"], "partial")

    def test_omitted_suite_reported_missing(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants.json").write_text(json.dumps(_suite_payload("invariants")))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(report["overall_status"], "partial")
        by_name = {s["suite"]: s for s in report["suites"]}
        self.assertEqual(by_name["promptrender"]["status"], "missing")
        self.assertEqual(by_name["promptrender"]["fixture_evidence_status"], "missing")

    def test_duplicate_shards_identical_vs_conflicting(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants-1.json").write_text(json.dumps(_suite_payload("invariants", shard="1/2")))
            Path(tmp, "invariants-2.json").write_text(json.dumps(_suite_payload("invariants", shard="2/2")))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender")))
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        by_name = {s["suite"]: s for s in report["suites"]}
        self.assertTrue(by_name["invariants"]["duplicate_shards"])
        self.assertFalse(by_name["invariants"]["conflicting_shards"])
        self.assertEqual(report["overall_status"], "verified")

        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "invariants-1.json").write_text(json.dumps(_suite_payload("invariants", shard="1/2", outcome="passed")))
            Path(tmp, "invariants-2.json").write_text(json.dumps(_suite_payload("invariants", shard="2/2", outcome="violated", violations=1)))
            Path(tmp, "promptrender.json").write_text(json.dumps(_suite_payload("promptrender")))
            conflict = invariant_evidence.reconcile(tmp, revision="abc123")
        by_name = {s["suite"]: s for s in conflict["suites"]}
        self.assertTrue(by_name["invariants"]["conflicting_shards"])
        self.assertEqual(by_name["invariants"]["status"], "unknown")
        self.assertEqual(conflict["overall_status"], "unknown")

    def test_records_of_two_machines_with_one_file_name_and_other_exemptions_conflict(self):
        for exemptions, conflicting in (((), False), (("internal/x",), True)):
            with self.subTest(exemptions=exemptions), tempfile.TemporaryDirectory() as tmp:
                for machine, keys in (("linux", ()), ("macos", exemptions)):
                    Path(tmp, machine).mkdir()
                    Path(tmp, machine, "invariants-unsharded-7.json").write_text(
                        json.dumps(_suite_payload("invariants", selection=machine, exemptions=keys))
                    )
                report = invariant_evidence.reconcile(tmp, expected_suites=("invariants",), revision="abc123")
                suite = report["suites"][0]
                self.assertEqual(suite["shard_records"], 2)
                self.assertEqual(suite["conflicting_shards"], conflicting)
                self.assertEqual(suite["status"], "unknown" if conflicting else "verified")

    def test_missing_evidence_dir_reports_missing(self):
        with tempfile.TemporaryDirectory() as tmp:
            report = invariant_evidence.reconcile(tmp, revision="abc123")
        self.assertEqual(report["overall_status"], "missing")
        self.assertEqual(report["overall_fixture_evidence"], "missing")

    def test_explicit_only_changed_file_mapping_and_working_tree_status_in_real_git_repo(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp) / "repo"
            repo.mkdir()
            env = {
                "GIT_AUTHOR_NAME": "Test",
                "GIT_AUTHOR_EMAIL": "test@example.com",
                "GIT_COMMITTER_NAME": "Test",
                "GIT_COMMITTER_EMAIL": "test@example.com",
            }
            subprocess.run(["git", "init", "-q"], cwd=repo, check=True)
            (repo / "base.txt").write_text("base\n", encoding="utf-8")
            subprocess.run(["git", "add", "base.txt"], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "base"], cwd=repo, env=env, check=True)
            base_sha = subprocess.run(["git", "rev-parse", "HEAD"], cwd=repo, capture_output=True, text=True, check=True).stdout.strip()

            (repo / "changed.go").write_text("package p\n", encoding="utf-8")
            (repo / "gr\u00fc\u00df e.go").write_text("package p\n", encoding="utf-8")
            subprocess.run(["git", "add", "--all"], cwd=repo, check=True)
            subprocess.run(["git", "commit", "-q", "-m", "change"], cwd=repo, env=env, check=True)
            head_sha = subprocess.run(["git", "rev-parse", "HEAD"], cwd=repo, capture_output=True, text=True, check=True).stdout.strip()

            # Valid base + clean tree
            cf_status, files = invariant_evidence._git_changed_files(base_sha, repo=repo)
            self.assertEqual(cf_status, "available")
            self.assertEqual(sorted(files), ["changed.go", "gr\u00fc\u00df e.go"])
            self.assertEqual(invariant_evidence._git_working_tree_status(repo=repo), "clean")

            # Dirty tree
            (repo / "untracked.txt").write_text("dirty\n", encoding="utf-8")
            self.assertEqual(invariant_evidence._git_working_tree_status(repo=repo), "dirty")

            # Missing base -> unavailable (distinct from empty)
            bad_status, bad_files = invariant_evidence._git_changed_files("0" * 40, repo=repo)
            self.assertEqual(bad_status, "unavailable")
            self.assertEqual(bad_files, [])

            # Non-git directory -> working_tree_status == "unknown" (distinct from clean)
            non_git = Path(tmp) / "not-a-repo"
            non_git.mkdir()
            self.assertEqual(invariant_evidence._git_working_tree_status(repo=non_git), "unknown")

            ev_dir = Path(tmp) / "evidence"
            ev_dir.mkdir()
            (ev_dir / "invariants.json").write_text(json.dumps(_suite_payload("invariants", revision=head_sha)))
            (ev_dir / "promptrender.json").write_text(json.dumps(_suite_payload("promptrender", revision=head_sha)))

            ok_report = invariant_evidence.reconcile(
                ev_dir,
                revision=head_sha,
                changed_files=files,
                changed_files_status=cf_status,
                working_tree_status="dirty",
            )
            self.assertEqual(ok_report["changed_files_status"], "available")
            self.assertEqual(ok_report["working_tree_status"], "dirty")
            self.assertEqual(ok_report["changed_files"], [
                {"path": "changed.go", "status": "unknown", "rules": []},
                {"path": "gr\u00fc\u00df e.go", "status": "unknown", "rules": []},
            ])
            ok_md = invariant_evidence.render_markdown(ok_report)
            self.assertIn("uncommitted changes present", ok_md)
            self.assertIn("0 explicitly mapped, 2 unknown", ok_md)

            unavail_report = invariant_evidence.reconcile(
                ev_dir,
                revision=head_sha,
                changed_files=bad_files,
                changed_files_status=bad_status,
                working_tree_status="unknown",
            )
            self.assertEqual(unavail_report["changed_files_status"], "unavailable")
            self.assertEqual(unavail_report["working_tree_status"], "unknown")
            unavail_md = invariant_evidence.render_markdown(unavail_report)
            self.assertIn("` (unknown)", unavail_md)
            self.assertIn("Changed Code Mapping: unavailable (git diff failed)", unavail_md)


class InvariantEvidenceCommandTests(unittest.TestCase):
    """The commands that the workflow and `./task report:invariants` run, in a repository of their own."""

    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="invariant-evidence-")
        self.addCleanup(temp.cleanup)
        self.temp = Path(temp.name)
        self.repo = self.temp / "repo"
        self.script = self.repo / "scripts" / "verification_lifecycle" / "invariant_evidence.py"
        self.script.parent.mkdir(parents=True)
        shutil.copyfile(invariant_evidence.__file__, self.script)
        self.git("init", "-q")
        self.base = self.commit("base")
        (self.repo / "changed.go").write_text("package p\n", encoding="utf-8")

    def git(self, *arguments):
        return subprocess.run(["git", "-c", "user.name=Test", "-c", "user.email=test@example.com", *arguments],
                              cwd=self.repo, check=True, capture_output=True, text=True).stdout.strip()

    def commit(self, message):
        self.git("add", "--all")
        self.git("commit", "-q", "-m", message)
        return self.git("rev-parse", "HEAD")

    def command(self, *arguments, **env):
        return subprocess.run([sys.executable, str(self.script), *map(str, arguments)], cwd=self.temp,
                              env={**os.environ, **env}, capture_output=True, text=True)

    def test_the_workflow_report_lands_in_its_files_and_in_the_step_summary(self):
        head = self.commit("change")
        evidence = self.temp / "evidence" / "linux"
        evidence.mkdir(parents=True)
        for suite in ("invariants", "promptrender"):
            (evidence / f"{suite}.json").write_text(json.dumps(_suite_payload(suite, revision=head, enrolled=True)))
        summary = self.temp / "summary.md"
        summary.write_text("earlier step\n")
        out = self.temp / "report"
        run = self.command("reconcile", "--evidence-dir", evidence.parent, "--output-json", out / "evidence.json",
                           "--output-md", out / "evidence.md", "--revision", head, "--selection", "fast",
                           "--change-base", self.base, "--step-summary", GITHUB_STEP_SUMMARY=str(summary))
        self.assertEqual(run.returncode, 0, run.stderr)
        report = json.loads((out / "evidence.json").read_text())
        self.assertEqual((report["revision"], report["selection"], report["overall_status"]), (head, "fast", "verified"))
        self.assertEqual([item["path"] for item in report["changed_files"]], ["changed.go"])
        self.assertEqual(summary.read_text(), "earlier step\n" + (out / "evidence.md").read_text() + "\n")

    def test_the_local_report_records_its_own_run_and_keeps_a_failing_exit_status(self):
        payloads = self.temp / "payloads"
        payloads.mkdir()
        task = self.repo / "task"
        task.write_text(f"""#!{sys.executable}
import json, os, pathlib, sys
assert sys.argv[1:] == ["test:contract", "--", "./test/contract/invariants", "./test/contract/invariants/promptrender"]
for source in pathlib.Path({str(payloads)!r}).glob("*.json"):
    record = json.loads(source.read_text())
    record["revision"] = os.environ["PW_INVARIANT_EVIDENCE_REVISION"]
    record["selection"] = os.environ["PW_INVARIANT_EVIDENCE_SELECTION"]
    pathlib.Path(os.environ["PW_INVARIANT_EVIDENCE_DIR"], source.name).write_text(json.dumps(record))
sys.exit(int(os.environ["FIXTURE_EXIT"]))
""")
        task.chmod(0o755)
        head = self.commit("change")
        out = self.temp / "report"
        for code, outcome, status in ((0, "passed", "verified"), (3, "violated", "failed")):
            with self.subTest(status=status):
                (payloads / "invariants.json").write_text(json.dumps(
                    _suite_payload("invariants", outcome=outcome, exit_code=code)))
                (payloads / "promptrender.json").write_text(json.dumps(_suite_payload("promptrender")))
                run = self.command("collect-local", "--output-dir", out, "--change-base", self.base, FIXTURE_EXIT=str(code))
                self.assertEqual(run.returncode, code, run.stderr)
                report = json.loads((out / "invariant-evidence.json").read_text())
                self.assertEqual((report["revision"], report["overall_status"]), (head, status))
                self.assertEqual(report["working_tree_status"], "clean")
                self.assertEqual([item["path"] for item in report["changed_files"]], ["changed.go", "task"])
                self.assertIn((out / "invariant-evidence.md").read_text(), run.stdout)


if __name__ == "__main__":
    unittest.main()
