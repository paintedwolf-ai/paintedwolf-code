"""Execution checks for single-test workflow gates, issue intake required fields, and unified human reply rules."""
from __future__ import annotations

import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest

import yaml

from verification_tests.ci.workflows import workflow

REPO_ROOT = Path(__file__).resolve().parents[3]


def _step_run(workflow_name: str, job_name: str, step_name: str) -> str:
    job = workflow(workflow_name).jobs[job_name]
    matches = [step.raw["run"] for step in job.steps if step.raw.get("name") == step_name]
    if len(matches) != 1:
        raise AssertionError(f"expected one {step_name!r} step in {workflow_name}/{job_name}, found {len(matches)}")
    return matches[0]


def _extract_jq_expression(run_script: str) -> str:
    match = re.search(r"jq\s+-es\s+'([^']+)'", run_script, re.DOTALL)
    if not match:
        raise AssertionError(f"expected jq -es gate in step script:\n{run_script}")
    return match.group(1)


def _run_jq_gate(expr: str, events: list[dict[str, object]]) -> int:
    payload = "".join(json.dumps(event) + "\n" for event in events)
    proc = subprocess.run(
        ["jq", "-es", expr],
        input=payload,
        capture_output=True,
        text=True,
        check=False,
    )
    return proc.returncode


class SingleTestWorkflowGateTest(unittest.TestCase):
    def _assert_single_test_gate(self, workflow_name: str, job_name: str, step_name: str, package: str, test_name: str) -> None:
        script = _step_run(workflow_name, job_name, step_name)
        self.assertIn("PW_ARTIFACT_ROOT", script, f"{workflow_name}/{step_name} must isolate PW_ARTIFACT_ROOT")
        expr = _extract_jq_expression(script)

        # Exact package and test passed -> PASS.
        self.assertEqual(
            _run_jq_gate(expr, [{"Package": package, "Test": test_name, "Action": "pass"}]),
            0,
            f"{workflow_name}/{step_name} should pass when exact package and test pass",
        )
        # Other tests skipping alongside the required pass -> still PASS.
        self.assertEqual(
            _run_jq_gate(
                expr,
                [
                    {"Package": package, "Test": "TestUnrelatedOther", "Action": "skip"},
                    {"Package": package, "Test": test_name, "Action": "pass"},
                ],
            ),
            0,
            f"{workflow_name}/{step_name} should allow unrelated tests to skip",
        )
        # Required test skipped -> FAIL.
        self.assertNotEqual(
            _run_jq_gate(expr, [{"Package": package, "Test": test_name, "Action": "skip"}]),
            0,
            f"{workflow_name}/{step_name} must fail when required test is skipped",
        )
        # Required test deleted / absent -> FAIL.
        self.assertNotEqual(
            _run_jq_gate(expr, [{"Package": package, "Action": "pass"}]),
            0,
            f"{workflow_name}/{step_name} must fail when required test did not run",
        )
        # Same test name in a different package -> FAIL.
        self.assertNotEqual(
            _run_jq_gate(
                expr,
                [{"Package": "github.com/lycaon/lycaon/internal/other", "Test": test_name, "Action": "pass"}],
            ),
            0,
            f"{workflow_name}/{step_name} must require the exact package {package!r}",
        )

    def test_qualification_custody_gate_requires_exact_package_and_test_pass(self) -> None:
        self._assert_single_test_gate(
            "qualification",
            "custody",
            "Refuse custody in the prepared unsigned sidecar",
            "github.com/lycaon/lycaon/cmd/lycaon",
            "TestMacOSUnsignedReleaseCustodyRefusalPreservesLegacyFilesAndRefusesTokenPrint",
        )

    def test_platform_verification_path_identity_gate_requires_exact_package_and_test_pass(self) -> None:
        self._assert_single_test_gate(
            "platform-verification",
            "confinement",
            "macOS workspace path identity",
            "github.com/lycaon/lycaon/internal/session",
            "TestCapturePathIdentityPreservesDeviceID",
        )


class IssueIntakeRequiredFieldsTest(unittest.TestCase):
    def _run_intake(self, issue_body: str, action: str = "edited") -> dict[str, object]:
        wf = workflow("issue-intake")
        steps = wf.jobs["intake"].steps
        script_steps = [step.raw["with"]["script"] for step in steps if step.raw.get("with", {}).get("script")]
        self.assertEqual(len(script_steps), 1)
        intake_script = script_steps[0]

        forms = []
        for path in sorted((REPO_ROOT / ".github/ISSUE_TEMPLATE").glob("*.yml")):
            data = yaml.safe_load(path.read_text(encoding="utf-8"))
            if isinstance(data, dict) and data.get("body"):
                forms.append(data)

        with tempfile.TemporaryDirectory(prefix="issue-intake-test-") as tmp:
            forms_path = Path(tmp) / "issue-forms.json"
            forms_path.write_text(json.dumps(forms), encoding="utf-8")
            script_code = (
                "const addedLabels = [];\n"
                "const postedComments = [];\n"
                "const issue = { number: 42, state: 'open', user: { login: 'reporter' }, labels: [], body: process.env.TEST_ISSUE_BODY };\n"
                "const github = {\n"
                "  rest: {\n"
                "    issues: {\n"
                "      get: async () => ({ data: issue }),\n"
                "      addLabels: async ({ labels }) => { addedLabels.push(...labels); },\n"
                "      removeLabel: async () => {},\n"
                "      listComments: async () => [],\n"
                "      listEvents: async () => [],\n"
                "      createComment: async ({ body }) => { postedComments.push(body); },\n"
                "      updateComment: async ({ body }) => { postedComments.push(body); },\n"
                "    },\n"
                "  },\n"
                "  paginate: async () => [],\n"
                "};\n"
                "const context = { repo: { owner: 'paintedwolf-ai', repo: 'paintedwolf-code' }, payload: { action: process.env.TEST_ACTION, issue: { number: 42 } } };\n"
                "const core = { warning: () => {}, info: () => {} };\n"
                f"(async () => {{\n{intake_script}\nconsole.log(JSON.stringify({{ addedLabels, comments: postedComments }}));\n}})().catch((e) => {{ console.error(e); process.exit(1); }});\n"
            )
            env = os.environ.copy()
            env["RUNNER_TEMP"] = tmp
            env["TEST_ISSUE_BODY"] = issue_body
            env["TEST_ACTION"] = action
            proc = subprocess.run(
                ["node", "-e", script_code],
                cwd=REPO_ROOT,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, f"intake script failed: {proc.stderr}")
            return json.loads(proc.stdout)

    def test_edited_website_issue_with_empty_required_field_is_incomplete(self) -> None:
        complete_body = "\n".join([
            "### Page URL",
            "https://paintedwolf.ai/docs/",
            "",
            "### What is wrong",
            "The link to install returns 404 instead of the guide.",
            "",
            "### Browser and OS",
            "Safari 19 on macOS 26",
        ])
        complete_res = self._run_intake(complete_body)
        self.assertNotIn("needs-info", complete_res["addedLabels"])

        emptied_body = "\n".join([
            "### Page URL",
            "_No response_",
            "",
            "### What is wrong",
            "The link to install returns 404 instead of the guide.",
            "",
            "### Browser and OS",
            "Safari 19 on macOS 26",
        ])
        emptied_res = self._run_intake(emptied_body)
        self.assertIn("needs-info", emptied_res["addedLabels"])
        self.assertTrue(
            any("Page URL" in c for c in emptied_res["comments"]),
            f"expected missing Page URL in comments, got {emptied_res['comments']!r}",
        )

    def test_edited_bug_report_with_empty_required_answer_is_incomplete(self) -> None:
        base_bug = "\n".join([
            "### Before you file",
            "- [x] I searched existing issues and this is not already reported.",
            "- [x] This is one bug. I will file separate reports for separate bugs.",
            "- [x] I reproduced this on the latest release.",
            "- [x] Nothing I am pasting below contains secrets, credentials, or code I cannot publish. This issue will be public forever.",
            "",
            "### What happened",
            "{what_happened}",
            "",
            "### What should have happened",
            "It should save the setting.",
            "",
            "### Steps to reproduce",
            "1. Open settings. 2. Click save.",
            "",
            "### Is this a regression?",
            "No — it has never worked",
            "",
            "### Last working version",
            "_No response_",
            "",
            "### System information",
            "app version: 1.0.0",
            "den version: 1.0.0",
            "",
            "### Report id",
            "diagnostics-20261229-010203.zip",
            "",
            "### Which part of the app",
            "Settings",
            "",
            "### Log excerpt",
            "_No response_",
            "",
            "### Anything else",
            "_No response_",
        ])
        ok_res = self._run_intake(base_bug.format(what_happened="Saving failed with an error."))
        self.assertNotIn("needs-info", ok_res["addedLabels"])

        empty_res = self._run_intake(base_bug.format(what_happened=""))
        self.assertIn("needs-info", empty_res["addedLabels"])
        self.assertTrue(
            any("What happened" in c for c in empty_res["comments"]),
            f"expected missing What happened in comments, got {empty_res['comments']!r}",
        )


class UnifiedHumanReplyRuleTest(unittest.TestCase):
    def _run_sweep_and_stale(self, comment_user: dict[str, str]) -> tuple[bool, bool]:
        wf = workflow("issue-sweep")
        sweep_steps = [step.raw["with"]["script"] for step in wf.jobs["sweep"].steps if step.raw.get("with", {}).get("script")]
        self.assertEqual(len(sweep_steps), 1)
        sweep_script = sweep_steps[0]

        script_code = (
            "const { markStale } = require('./.github/scripts/issue-policy.cjs');\n"
            "const commentUser = JSON.parse(process.env.TEST_COMMENT_USER);\n"
            "const labeledAt = new Date(Date.now() - 20 * 86400000).toISOString();\n"
            "const replyAt = new Date(Date.now() - 10 * 86400000).toISOString();\n"
            "const staleIssue = { number: 7, state: 'open', locked: false, user: { login: 'author' }, labels: [{ name: 'stale' }], updated_at: labeledAt };\n"
            "let sweepClosed = false;\n"
            "let unstaled = false;\n"
            "const makeGithub = (forSweep) => ({\n"
            "  rest: {\n"
            "    search: { issuesAndPullRequests: 'search' },\n"
            "    issues: {\n"
            "      listForRepo: 'listForRepo',\n"
            "      listEvents: 'listEvents',\n"
            "      listComments: 'listComments',\n"
            "      addLabels: async ({ labels }) => { if (labels.includes('never-stale')) unstaled = true; },\n"
            "      removeLabel: async () => {},\n"
            "      createComment: async () => {},\n"
            "      update: async ({ state }) => { if (forSweep && state === 'closed') sweepClosed = true; },\n"
            "      get: async () => ({ data: staleIssue }),\n"
            "      lock: async () => {},\n"
            "    },\n"
            "  },\n"
            "  paginate: async (fn, params) => {\n"
            "    if (fn === 'search') return params.q.includes('label:\"stale\"') ? [staleIssue] : [];\n"
            "    if (fn === 'listForRepo') return [staleIssue];\n"
            "    if (fn === 'listEvents') return [{ event: 'labeled', label: { name: 'stale' }, created_at: labeledAt }];\n"
            "    if (fn === 'listComments') return [{ user: commentUser, created_at: replyAt }];\n"
            "    return [];\n"
            "  },\n"
            "});\n"
            "const context = { repo: { owner: 'paintedwolf-ai', repo: 'paintedwolf-code' } };\n"
            "const core = { info: () => {} };\n"
            "(async () => {\n"
            "  await markStale({ github: makeGithub(false), context, core });\n"
            "  const github = makeGithub(true);\n"
            f"  {sweep_script}\n"
            "  console.log(JSON.stringify({ keptOpenByStale: unstaled, keptOpenBySweep: !sweepClosed }));\n"
            "})().catch((e) => { console.error(e); process.exit(1); });\n"
        )
        env = os.environ.copy()
        env["DEBUG_ONLY"] = "false"
        env["LOCK_CLOSED_AFTER_DAYS"] = "14"
        env["UPVOTE_EXEMPT_THRESHOLD"] = "10"
        env["TEST_COMMENT_USER"] = json.dumps(comment_user)
        proc = subprocess.run(
            ["node", "-e", script_code],
            cwd=REPO_ROOT,
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, f"reply rule check failed: {proc.stderr}")
        data = json.loads(proc.stdout)
        return bool(data["keptOpenByStale"]), bool(data["keptOpenBySweep"])

    def test_non_author_human_reply_keeps_issue_open_in_both_jobs(self) -> None:
        kept_stale, kept_sweep = self._run_sweep_and_stale({"login": "bystander", "type": "User"})
        self.assertTrue(kept_stale, "markStale must keep issue open after non-author human reply")
        self.assertTrue(kept_sweep, "issue-sweep must keep issue open after non-author human reply")

    def test_author_reply_keeps_issue_open_in_both_jobs(self) -> None:
        kept_stale, kept_sweep = self._run_sweep_and_stale({"login": "author", "type": "User"})
        self.assertTrue(kept_stale)
        self.assertTrue(kept_sweep)

    def test_bot_reply_does_not_keep_issue_open_in_either_job(self) -> None:
        kept_stale, kept_sweep = self._run_sweep_and_stale({"login": "github-actions[bot]", "type": "Bot"})
        self.assertFalse(kept_stale, "bot reply must not unstale issue")
        self.assertFalse(kept_sweep, "bot reply must not prevent sweep close")


if __name__ == "__main__":
    unittest.main()
