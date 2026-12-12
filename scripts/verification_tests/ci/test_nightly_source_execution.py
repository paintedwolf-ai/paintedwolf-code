"""A nightly run binds the one commit and tree every stage verifies."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
import zipfile
from unittest.mock import patch

from ci_policy import nightly_evidence as evidence
from ci_policy import nightly_source as source

SOURCE = "a" * 40
CONTROLLER = "b" * 40
TREE = "c" * 40


class NightlySourceTests(unittest.TestCase):
    def select(self, environment, *, tooling=0, ancestor=0, head=CONTROLLER, candidate=False):
        defaults = {
            "GITHUB_REPOSITORY": "owner/repo",
            "GITHUB_EVENT_NAME": "workflow_dispatch",
            "GITHUB_REF": "refs/heads/main",
            "GITHUB_WORKFLOW_SHA": CONTROLLER,
            "GITHUB_SHA": CONTROLLER,
        }
        env = {**defaults, **environment}
        check_outputs = [TREE + "\n"] if env["GITHUB_EVENT_NAME"] == "pull_request" else [head + "\n", TREE + "\n"]

        def run_side_effect(argv, **kwargs):
            if argv[:2] == ["git", "merge-base"]:
                return subprocess.CompletedProcess(argv, ancestor)
            if argv[:2] == ["git", "diff"]:
                return subprocess.CompletedProcess(argv, tooling)
            return subprocess.CompletedProcess(argv, 0)

        with patch.object(source, "commit", side_effect=lambda value: value), \
                patch.object(source, "api", return_value={"object": {"sha": CONTROLLER}}), \
                patch.object(source.subprocess, "check_output", side_effect=check_outputs) as git, \
                patch("ci_policy.qualification_source.subprocess.check_output", side_effect=check_outputs), \
                patch.object(source.subprocess, "run", side_effect=run_side_effect) as run, \
                patch("ci_policy.qualification_source.subprocess.run", side_effect=run_side_effect):
            fn = source.select_candidate if candidate else source.select
            return fn(env), git, run

    def test_scheduled_run_verifies_its_own_commit_and_rejects_override(self):
        record, _, _ = self.select({"GITHUB_EVENT_NAME": "schedule", "NIGHTLY_SOURCE": ""})
        self.assertEqual(record, {"sha": CONTROLLER, "tree": TREE, "trusted_main": True})
        with self.assertRaisesRegex(ValueError, "pinned to their event commit"):
            self.select({"GITHUB_EVENT_NAME": "schedule", "NIGHTLY_SOURCE": SOURCE})

    def test_dispatch_on_main_requires_controller_ancestry_and_compatible_tooling(self):
        record, _, _ = self.select({"NIGHTLY_SOURCE": SOURCE})
        self.assertEqual(record, {"sha": SOURCE, "tree": TREE, "trusted_main": True})
        with self.assertRaisesRegex(ValueError, "different CI tooling"):
            self.select({"NIGHTLY_SOURCE": SOURCE}, tooling=1)
        with self.assertRaisesRegex(ValueError, "ancestor"):
            self.select({"NIGHTLY_SOURCE": SOURCE}, ancestor=1)
        with self.assertRaisesRegex(ValueError, "controller checkout"):
            self.select({"NIGHTLY_SOURCE": SOURCE}, head=SOURCE)

    def test_non_main_rehearsal_allows_branch_commit_with_compatible_tooling(self):
        record, _, _ = self.select({"GITHUB_REF": "refs/heads/topic", "NIGHTLY_SOURCE": SOURCE}, ancestor=1)
        self.assertEqual(record, {"sha": SOURCE, "tree": TREE, "trusted_main": False})
        with self.assertRaisesRegex(ValueError, "different CI tooling"):
            self.select({"GITHUB_REF": "refs/heads/topic", "NIGHTLY_SOURCE": SOURCE}, tooling=1)

    def test_candidate_selection_supports_pull_request_schedule_and_dispatch(self):
        pr, _, _ = self.select({"GITHUB_EVENT_NAME": "pull_request", "GITHUB_REF": "refs/pull/9/merge",
                                "GITHUB_SHA": SOURCE, "CANDIDATE_SOURCE": ""}, candidate=True)
        self.assertEqual(pr, {"sha": SOURCE, "tree": TREE, "trusted_main": False})
        with self.assertRaisesRegex(ValueError, "pull_request"):
            self.select({"GITHUB_EVENT_NAME": "pull_request", "GITHUB_SHA": SOURCE}, candidate=False)
        with self.assertRaisesRegex(ValueError, "unsupported event"):
            self.select({"GITHUB_EVENT_NAME": "push"}, candidate=True)
        dispatched, _, _ = self.select({"CANDIDATE_SOURCE": SOURCE}, candidate=True)
        self.assertEqual(dispatched, {"sha": SOURCE, "tree": TREE, "trusted_main": True})
        with self.assertRaisesRegex(ValueError, "ancestor"):
            self.select({"CANDIDATE_SOURCE": SOURCE}, ancestor=1, candidate=True)

    def test_command_reports_the_binding_or_refuses_an_inexact_source(self):
        with tempfile.TemporaryDirectory() as directory:
            output, summary = Path(directory) / "output", Path(directory) / "summary"
            environment = {"GITHUB_OUTPUT": str(output), "GITHUB_STEP_SUMMARY": str(summary)}
            with patch.dict(source.os.environ, environment), \
                    patch.object(source, "select", return_value={"sha": SOURCE, "tree": TREE, "trusted_main": True}):
                self.assertEqual(source.main([]), 0)
            self.assertEqual(dict(line.split("=", 1) for line in output.read_text().splitlines()),
                             {"sha": SOURCE, "tree": TREE, "trusted-main": "true"})
            self.assertIn(SOURCE, summary.read_text())
            with patch.dict(source.os.environ, environment), \
                    patch.object(source, "select_candidate", return_value={"sha": SOURCE, "tree": TREE, "trusted_main": False}):
                self.assertEqual(source.main(["candidate"]), 0)
            self.assertIn("Candidate source", summary.read_text())
            for refusal in (ValueError("qualification source must be a full commit SHA"),
                            subprocess.CalledProcessError(128, ["git"])):
                with patch.dict(source.os.environ, environment), patch.object(source, "select", side_effect=refusal), \
                        patch("builtins.print") as said:
                    self.assertEqual(source.main([]), 1)
                self.assertIn("::error title=Nightly source::", said.call_args.args[0])
            self.assertEqual(len(output.read_text().splitlines()), 6)


class NightlyEvidenceTests(unittest.TestCase):
    def test_only_a_full_nightly_on_the_exact_source_and_tree_is_reused(self):
        qualification = {"repository": "owner/repo", "source_sha": SOURCE, "source_tree": TREE}
        run = dict(id=43, run_attempt=2, head_sha=CONTROLLER, head_branch="main",
                   display_title=f"Nightly {SOURCE}", event="schedule", conclusion="success")
        exact = evidence.identity("owner/repo", SOURCE, TREE, 43, 2, CONTROLLER)
        cases = (
            ("exact", run, exact, 43),
            ("manual", {**run, "event": "workflow_dispatch"}, exact, 43),
            ("partial", run, None, None),
            ("wrong commit", run, {**exact, "source_sha": CONTROLLER}, None),
            ("wrong tree", run, {**exact, "source_tree": CONTROLLER}, None),
            ("wrong controller", run, {**exact, "controller_sha": SOURCE}, None),
            ("old attempt", run, {**exact, "run_attempt": 1}, None),
            ("branch", {**run, "head_branch": "topic"}, exact, None),
            ("red", {**run, "conclusion": "failure"}, exact, None),
        )
        for label, offered, record, expected in cases:
            with self.subTest(label=label), patch.object(evidence, "pages", return_value=[offered]), \
                    patch.object(evidence, "from_run", return_value=record):
                self.assertEqual(evidence.matching_run(qualification), expected)

    def test_nightly_receipt_refuses_a_checkout_other_than_the_selected_source(self):
        with patch.object(evidence.subprocess, "check_output", side_effect=[CONTROLLER, TREE]), \
                self.assertRaisesRegex(ValueError, "checkout differs"):
            evidence.write({"SOURCE_SHA": SOURCE, "SOURCE_TREE": TREE})

    def test_nightly_receipt_records_the_verified_source_and_its_run(self):
        environment = {"SOURCE_SHA": SOURCE, "SOURCE_TREE": TREE, "GITHUB_REPOSITORY": "owner/repo",
                       "GITHUB_RUN_ID": "43", "GITHUB_RUN_ATTEMPT": "2", "GITHUB_SHA": CONTROLLER}
        with tempfile.TemporaryDirectory() as directory, \
                patch.object(evidence.subprocess, "check_output", side_effect=[SOURCE + "\n", TREE + "\n"]), \
                patch.object(evidence, "Path", side_effect=lambda name: Path(directory) / name):
            evidence.write(environment)
            record = json.loads((Path(directory) / "nightly-source.json").read_text())
        self.assertEqual(record, evidence.identity("owner/repo", SOURCE, TREE, 43, 2, CONTROLLER))

    def test_an_unreadable_nightly_record_is_passed_over_for_the_next_run(self):
        qualification = {"repository": "owner/repo", "source_sha": SOURCE, "source_tree": TREE}
        run = dict(id=43, run_attempt=1, head_sha=CONTROLLER, head_branch="main",
                   display_title=f"Nightly {SOURCE}", event="schedule", conclusion="success")
        later = {**run, "id": 44}
        records = [zipfile.BadZipFile("truncated"), evidence.identity("owner/repo", SOURCE, TREE, 44, 1, CONTROLLER)]
        with patch.object(evidence, "pages", return_value=[run, later]), \
                patch.object(evidence, "from_run", side_effect=records):
            self.assertEqual(evidence.matching_run(qualification), 44)

    def test_selection_reports_reuse_only_for_a_matching_nightly(self):
        qualification = {"version": 1, "repository": "owner/repo", "event": "workflow_dispatch", "run_id": 9,
                         "run_attempt": 1, "source_sha": SOURCE, "source_tree": TREE, "controller_sha": CONTROLLER}
        cases = (("match", {"return_value": 43}, "nightly-run-id=43\n", "Reusing full nightly run 43"),
                 ("none", {"return_value": None}, "", "Verification runs on the candidate"),
                 ("api down", {"side_effect": OSError("unreachable")}, "", "Verification runs on the candidate"))
        for label, lookup, output, summary in cases:
            with self.subTest(label=label), tempfile.TemporaryDirectory() as directory:
                files = Path(directory) / "output", Path(directory) / "summary"
                environment = {"QUALIFICATION_RECORD": json.dumps(qualification),
                               "GITHUB_OUTPUT": str(files[0]), "GITHUB_STEP_SUMMARY": str(files[1])}
                with patch.object(evidence, "matching_run", **lookup):
                    evidence.select(environment)
                self.assertEqual(files[0].read_text() if files[0].exists() else "", output)
                self.assertIn(summary, files[1].read_text())
        unbound = {"QUALIFICATION_RECORD": json.dumps({**qualification, "source_sha": "main"})}
        with self.assertRaisesRegex(ValueError, "bound qualification source"):
            evidence.select(unbound)

    def test_command_runs_the_named_operation(self):
        for operation in ("write", "select"):
            with self.subTest(operation=operation), patch.object(sys, "argv", ["nightly_evidence", operation]), \
                    patch.object(evidence, operation) as chosen:
                with patch.dict(evidence.os.environ, {"MARK": operation}):
                    evidence.main()
                    self.assertEqual(chosen.call_args.args[0]["MARK"], operation)


if __name__ == "__main__":
    unittest.main()
