import json
from pathlib import Path
import re
import tempfile
import unittest
from unittest.mock import patch

from ci_policy import verification_report as ci


def _assert_balanced_markdown(test_case, text):
    """Verify every Markdown code fence and <details> block is properly closed."""
    open_fence = None
    for line in text.splitlines():
        match = re.match(r"^ {0,3}(`{3,})(.*)$", line)
        if not match:
            continue
        ticks, rest = match.group(1), match.group(2)
        if open_fence is None:
            test_case.assertNotIn("`", rest)
            open_fence = len(ticks)
        elif len(ticks) >= open_fence and rest.strip() == "":
            open_fence = None
    test_case.assertIsNone(open_fence, "unclosed Markdown code fence in summary")
    test_case.assertEqual(text.count("<details>"), text.count("</details>"))


class VerificationReportTests(unittest.TestCase):
    def test_every_job_records_the_commit_and_tree_it_checked_out(self):
        with patch.object(ci.subprocess, "check_output", side_effect=["a" * 40 + "\n", "b" * 40 + "\n"]) as git:
            self.assertEqual(ci.source(), {"sha": "a" * 40, "tree": "b" * 40})
        self.assertEqual([call.args[0] for call in git.call_args_list],
                         [["git", "rev-parse", "HEAD"], ["git", "rev-parse", "HEAD^{tree}"]])

    def test_report_names_what_did_not_pass_in_the_summary_and_annotations(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            batch = root / "verification" / "batch"
            (batch / "stage-001-failures").mkdir(parents=True)
            output = batch / "stage-001-failures" / "pkg.log"
            output.write_text("=== RUN   TestOther\n=== PAUSE TestOther\n--- PASS: TestOther (0.01s)\n"
                              "=== RUN   TestBudget\n    budget_test.go:31: over cap\n--- FAIL: TestBudget (0.02s)\n")
            log = batch / "stage-002.log"
            log.write_text("\n".join(f"line {index}" for index in range(ci.EXCERPT_LINES + 10)) + "\n")
            receipts = {
                "1-go.json": {"status": "failed", "names": ["test:full"], "evidence": [{"stage": "test:full", "results": {
                    "example/pkg": {"status": "failed", "tests": ["TestBudget"], "output": str(output)},
                    "example/other": {"status": "passed"}}}]},
                "2-task.json": {"status": "failed", "names": ["lint:full"], "evidence": [{"stage": "lint:full", "results": {
                    "task": {"status": "failed", "log": str(log)}}}]},
                "3-stopped.json": {"status": "unverified", "names": ["den:test"], "evidence": [],
                                   "reason": "cancelled before admission"},
                "4-passed.json": {"status": "passed", "names": ["build"], "evidence": []},
            }
            for name, receipt in receipts.items():
                (batch / name).write_text(json.dumps(receipt))
            (batch / "1-go.progress.json").write_text("{}")
            (root / "ci").mkdir(parents=True)
            (root / "ci" / "run.json").write_text(json.dumps({
                "lane": "ready", "targets": ["test:full", "lint:full", "den:test", "build"],
                "started_at": 100.0, "finished_at": 160.0, "status": "failed"
            }))
            summary = root / "summary.md"
            source = {"sha": "a" * 40, "tree": "b" * 40}
            with patch.object(ci, "artifact_root", return_value=root), patch.object(ci, "source", return_value=source), \
                    patch.dict(ci.os.environ, {"GITHUB_STEP_SUMMARY": str(summary)}), \
                    patch("builtins.print") as printed:
                ci.report("failure")
            record = json.loads((root / "ci" / "run.json").read_text())
            self.assertEqual(record["passed_stages"], [])
            self.assertEqual(json.loads((root / "ci" / "source.json").read_text()), source)
            # When a stage inside a batch receipt passes all subjects, passed_stages records it.
            receipts["1-go.json"]["evidence"].append({"stage": "build", "results": {"task": {"status": "passed"}}})
            (batch / "1-go.json").write_text(json.dumps(receipts["1-go.json"]))
            with patch.object(ci, "artifact_root", return_value=root), patch.object(ci, "source", return_value=source), \
                    patch.dict(ci.os.environ, {"GITHUB_STEP_SUMMARY": str(summary)}), \
                    patch("builtins.print"):
                ci.report("failure")
            record = json.loads((root / "ci" / "run.json").read_text())
            self.assertEqual(record["passed_stages"], ["build"])
            text = summary.read_text()
            self.assertIn("- **failed** `test:full` · `example/pkg`: `TestBudget`", text)
            self.assertIn("budget_test.go:31: over cap", text)
            self.assertIn("--- FAIL: TestBudget", text)
            self.assertNotIn("TestOther", text)
            self.assertNotIn("example/other", text)
            self.assertIn("- **failed** `lint:full`", text)
            self.assertIn(f"line {ci.EXCERPT_LINES + 9}", text)
            self.assertNotIn("line 9\n", text)
            self.assertIn("- **unverified** `den:test` (cancelled before admission)", text)
            self.assertNotIn("`build`", text)
            annotations = [call.args[0].splitlines()[0] for call in printed.call_args_list]
            self.assertEqual(annotations, [
                "::error title=test:full failed::example/pkg: TestBudget",
                "::error title=lint:full failed::see the job summary",
                "::error title=den:test unverified::cancelled before admission",
            ])

    def test_report_lists_top_ten_packages_closest_to_ceiling_and_notes_unavailable(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            batch = root / "verification" / "batch"
            batch.mkdir(parents=True)
            ceiling = 3584 * ci.MIB
            results = {}
            for index in range(1, 13):
                ratio = round(0.10 + index * 0.07, 4)
                peak = int(ceiling * ratio)
                results[f"example/pkg{index:02d}"] = {
                    "status": "passed",
                    "memory": {
                        "peak_bytes": peak,
                        "limit_bytes": ceiling,
                        "ratio": ratio,
                        "source": "proc_vmhwm" if index == 12 else "wait4_ru_maxrss",
                        "lower_bound": index == 12,
                    },
                }
            results["example/missing1"] = {
                "status": "passed",
                "memory": {"peak_bytes": None, "limit_bytes": ceiling, "ratio": None,
                           "source": "unavailable", "lower_bound": False},
            }
            results["example/missing2"] = {
                "status": "passed",
                "memory": {"peak_bytes": None, "limit_bytes": ceiling, "ratio": None,
                           "source": "unavailable", "lower_bound": False},
            }
            receipt = {"status": "passed", "names": ["test:contract"],
                       "evidence": [{"stage": "test:contract", "results": results}]}
            (batch / "1-go.json").write_text(json.dumps(receipt))
            # A duplicate receipt with a lower peak for pkg12 must not overwrite the higher peak.
            duplicate = {"status": "passed", "names": ["test:contract"],
                         "evidence": [{"stage": "test:contract", "results": {
                             "example/pkg12": {
                                 "status": "passed",
                                 "memory": {"peak_bytes": 100 * ci.MIB, "limit_bytes": ceiling, "ratio": 0.0279,
                                            "source": "wait4_ru_maxrss", "lower_bound": False},
                             }}}]}
            (batch / "2-go.json").write_text(json.dumps(duplicate))
            (batch / "1-go.progress.json").write_text("{}")
            (root / "ci").mkdir(parents=True)
            (root / "ci" / "run.json").write_text(json.dumps({
                "lane": "ready", "targets": ["test:contract"],
                "started_at": 100.0, "finished_at": 160.0, "status": "passed",
            }))
            summary = root / "summary.md"
            source = {"sha": "a" * 40, "tree": "b" * 40}
            with patch.object(ci, "artifact_root", return_value=root), patch.object(ci, "source", return_value=source), \
                    patch.dict(ci.os.environ, {"GITHUB_STEP_SUMMARY": str(summary)}):
                ci.report("success")
            text = summary.read_text()
            self.assertIn("#### Peak package memory", text)
            self.assertIn("`example/pkg12`", text)
            self.assertIn("`proc_vmhwm` (lower bound)", text)
            self.assertIn("`example/pkg03`", text)
            self.assertNotIn("`example/pkg02`", text)
            self.assertNotIn("`example/pkg01`", text)
            self.assertNotIn("`example/missing1`", text)
            self.assertIn("2 packages had unavailable memory observations.", text)
            self.assertLess(text.index("`example/pkg12`"), text.index("`example/pkg11`"))
            self.assertLess(text.index("`example/pkg11`"), text.index("`example/pkg03`"))

    def test_report_renders_package_launch_summary_and_unavailable_fields(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "ci").mkdir(parents=True)
            (root / "verification").mkdir(parents=True)
            (root / "ci" / "run.json").write_text(json.dumps({
                "lane": "behavior", "targets": ["test:full"],
                "started_at": 100.0, "finished_at": 160.0, "status": "passed",
            }))
            (root / "ci" / "timings.json").write_text(json.dumps({
                "launch": {
                    "selected": 10, "measured": 7, "unmeasured": 3, "launched": 10,
                    "largest": {
                        "package": "example/slow", "seconds": 42.5, "measured": False,
                        "planned_rank": 1, "observed_rank": 4, "start_offset": 2.125,
                    },
                },
            }))
            summary = root / "summary.md"
            source = {"sha": "a" * 40, "tree": "b" * 40}
            with patch.object(ci, "artifact_root", return_value=root), patch.object(ci, "source", return_value=source), \
                    patch.dict(ci.os.environ, {"GITHUB_STEP_SUMMARY": str(summary)}):
                ci.report("success")
            text = summary.read_text()
            self.assertIn("#### Package launch", text)
            self.assertIn("10 selected, 7 measured, 3 unmeasured, 10 launched.", text)
            self.assertIn("| `example/slow` | 1 | 4 | 2.125s | 42.500s |", text)
            # Missing stream and offset render as unavailable, never 0 or 0.000s.
            (root / "ci" / "timings.json").write_text(json.dumps({
                "launch": {
                    "selected": 10, "measured": 7, "unmeasured": 3, "launched": None,
                    "largest": {
                        "package": "example/slow", "seconds": 42.5, "measured": False,
                        "planned_rank": 1, "observed_rank": None, "start_offset": None,
                    },
                },
            }))
            summary.unlink()
            with patch.object(ci, "artifact_root", return_value=root), patch.object(ci, "source", return_value=source), \
                    patch.dict(ci.os.environ, {"GITHUB_STEP_SUMMARY": str(summary)}):
                ci.report("success")
            text = summary.read_text()
            self.assertIn("launch stream unavailable.", text)
            self.assertIn("| `example/slow` | 1 | unavailable | unavailable | 42.500s |", text)

    def test_oversized_single_line_excerpt_is_bounded_with_balanced_fences(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            batch = root / "verification" / "batch"
            (batch / "stage-001-failures").mkdir(parents=True)
            oversized = batch / "stage-001-failures" / "pkg.log"
            payload = '{"event":"failure","detail":"' + ("x" * (2 * ci.MIB)) + '"}'
            oversized.write_text(payload + "\n", encoding="utf-8")
            receipt = {
                "status": "failed",
                "names": ["test:full"],
                "evidence": [{"stage": "test:full", "results": {
                    "example/big": {"status": "failed", "tests": ["TestHugeLine"], "output": str(oversized)},
                }}],
            }
            (batch / "1-go.json").write_text(json.dumps(receipt))
            (root / "ci").mkdir(parents=True)
            (root / "ci" / "run.json").write_text(json.dumps({
                "lane": "ready", "targets": ["test:full"],
                "started_at": 100.0, "finished_at": 160.0, "status": "failed",
            }))
            summary = root / "summary.md"
            source = {"sha": "a" * 40, "tree": "b" * 40}
            with patch.object(ci, "artifact_root", return_value=root), patch.object(ci, "source", return_value=source), \
                    patch.dict(ci.os.environ, {"GITHUB_STEP_SUMMARY": str(summary)}), \
                    patch("builtins.print"):
                ci.report("failure")
            raw = summary.read_bytes()
            self.assertLessEqual(len(raw), ci.STEP_SUMMARY_MAX_BYTES)
            text = raw.decode("utf-8")
            self.assertIn('{"event":"failure","detail":"', text)
            self.assertIn(ci.LINE_TRUNCATED_SUFFIX, text)
            self.assertIn("uploaded verification artifacts", text)
            _assert_balanced_markdown(self, text)

    def test_multiple_failures_exceeding_cap_are_bounded_and_balanced(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            batch = root / "verification" / "batch"
            (batch / "stage-001-failures").mkdir(parents=True)
            results = {}
            for index in range(30):
                out = batch / "stage-001-failures" / f"pkg-{index:02d}.log"
                lines = [f"failure {index:02d} line {line:02d}: " + ("a" * 400) for line in range(ci.EXCERPT_LINES)]
                out.write_text("\n".join(lines) + "\n", encoding="utf-8")
                results[f"example/pkg{index:02d}"] = {
                    "status": "failed",
                    "tests": [f"TestFailure{index:02d}"],
                    "output": str(out),
                }
            receipt = {
                "status": "failed",
                "names": ["test:full"],
                "evidence": [{"stage": "test:full", "results": results}],
            }
            (batch / "1-go.json").write_text(json.dumps(receipt))
            (root / "ci").mkdir(parents=True)
            (root / "ci" / "run.json").write_text(json.dumps({
                "lane": "ready", "targets": ["test:full"],
                "started_at": 100.0, "finished_at": 160.0, "status": "failed",
            }))
            summary = root / "summary.md"
            source = {"sha": "a" * 40, "tree": "b" * 40}
            with patch.object(ci, "artifact_root", return_value=root), patch.object(ci, "source", return_value=source), \
                    patch.dict(ci.os.environ, {"GITHUB_STEP_SUMMARY": str(summary)}), \
                    patch("builtins.print"):
                ci.report("failure")
            raw = summary.read_bytes()
            self.assertLessEqual(len(raw), ci.STEP_SUMMARY_MAX_BYTES)
            text = raw.decode("utf-8")
            self.assertIn("`example/pkg00`", text)
            self.assertIn("`example/pkg29`", text)
            self.assertIn("uploaded verification artifacts", text)
            _assert_balanced_markdown(self, text)

    def test_many_failures_omit_excess_headings_and_stay_within_cap(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            log = root / "stage.log"
            log.write_text("\n".join(f"tail line {i}: " + ("z" * 300) for i in range(40)) + "\n", encoding="utf-8")
            found = [
                {"stage": "test:full", "subject": f"example/pkg{i:03d}", "status": "failed",
                 "tests": [f"TestCase{i:03d}"], "output": None, "log": str(log)}
                for i in range(40)
            ]
            cap = 2048
            text = ci.render_summary("failure", {"targets": ["test:full"], "started_at": 100.0,
                                                 "finished_at": 160.0, "status": "running"},
                                     found, [], 0, max_bytes=cap)
            raw = text.encode("utf-8")
            self.assertLessEqual(len(raw), cap)
            self.assertIn("omitted to stay within the step summary size limit", text)
            self.assertIn("uploaded verification artifacts", text)
            _assert_balanced_markdown(self, text)

    def test_multibyte_utf8_truncation_preserves_valid_boundaries(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for token in ("é", "中", "🐺"):
                out = root / f"{ord(token)}.log"
                # Repeat multibyte characters well past EXCERPT_LINE_MAX_BYTES so the cut lands mid-character.
                out.write_text(token * (ci.EXCERPT_LINE_MAX_BYTES + 17) + "\n", encoding="utf-8")
                failure = {"stage": "test:full", "subject": "example/utf8", "status": "failed",
                           "tests": ["TestUTF8"], "output": str(out), "log": None}
                summary = ci.render_summary("failure", {}, [failure], [], 0, max_bytes=ci.STEP_SUMMARY_MAX_BYTES)
                raw = summary.encode("utf-8")
                self.assertLessEqual(len(raw), ci.STEP_SUMMARY_MAX_BYTES)
                decoded = raw.decode("utf-8")
                self.assertNotIn("\ufffd", decoded)
                self.assertIn(token, decoded)
                self.assertIn(ci.LINE_TRUNCATED_SUFFIX, decoded)
                _assert_balanced_markdown(self, decoded)
            # Direct helper boundary checks including 0 and tiny caps smaller than suffix.
            self.assertEqual(ci._truncate_utf8("🐺🐺", 0), ("", True))
            clipped, was_clipped = ci._truncate_utf8("🐺🐺🐺", 5, suffix="…end")
            self.assertTrue(was_clipped)
            self.assertLessEqual(len(clipped.encode("utf-8")), 5)
            clipped.encode("utf-8").decode("utf-8")

    def test_code_fences_remain_balanced_when_output_contains_backticks_and_tight_caps(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            out = root / "fenced.log"
            out.write_text("before\n```json\n{\"a\": 1}\n```\nafter\n", encoding="utf-8")
            failure = {"stage": "test:full", "subject": "example/md", "status": "failed",
                       "tests": ["TestFence"], "output": str(out), "log": None}
            text = ci.render_summary("failure", {}, [failure], [], 0)
            self.assertIn("````text", text)
            self.assertLessEqual(len(text.encode("utf-8")), ci.STEP_SUMMARY_MAX_BYTES)
            _assert_balanced_markdown(self, text)
            # Empty file and tiny excerpt cap edge cases.
            empty = root / "empty.log"
            empty.write_text("", encoding="utf-8")
            self.assertEqual(ci.excerpt({"output": str(empty), "log": None}), [])
            tiny = ci.excerpt(failure, max_bytes=32)
            self.assertLessEqual(len("\n".join(tiny).encode("utf-8")), 32)
            # Tail log excerpt truncation preserves the end of the log.
            tail_log = root / "tail.log"
            tail_log.write_text("\n".join(f"line-{i:02d}-" + ("q" * 200) for i in range(30)) + "\n", encoding="utf-8")
            tail_lines = ci.excerpt({"output": None, "log": str(tail_log)}, max_bytes=600)
            self.assertEqual(tail_lines[0], ci.EXCERPT_TRUNCATED_NOTE)
            self.assertIn("line-29-", tail_lines[-1])
            self.assertLessEqual(len("\n".join(tail_lines).encode("utf-8")), 600)
            # Single line larger than excerpt budget after line cap triggers fallback clip.
            one_big = root / "one_big.log"
            one_big.write_text("m" * 2000 + "\n", encoding="utf-8")
            clipped_lines = ci.excerpt({"output": str(one_big), "log": None}, max_bytes=300)
            self.assertLessEqual(len("\n".join(clipped_lines).encode("utf-8")), 300)

    def test_oversized_metadata_falls_back_to_short_intact_summary_without_slicing(self):
        huge_record = {
            "targets": [f"target-{i:04d}-" + ("t" * 200) for i in range(2000)],
            "started_at": 100.0,
            "finished_at": 160.0,
            "status": "failed",
        }
        failure = {"stage": "test:full", "subject": "example/pkg", "status": "failed",
                   "tests": ["TestMeta"], "output": None, "log": None}
        # Huge targets metadata exceeds the full 256 KiB cap: falls back cleanly without slicing.
        fallback = ci.render_summary("failure", huge_record, [failure], [], 0)
        self.assertEqual(fallback, ci.FALLBACK_SUMMARY)
        self.assertLessEqual(len(fallback.encode("utf-8")), ci.STEP_SUMMARY_MAX_BYTES)
        self.assertIn("uploaded verification artifacts", fallback)
        _assert_balanced_markdown(self, fallback)
        # Header fits alone, but header + Not passed + notice + footer exceeds cap: falls back cleanly.
        tight_cap = 320
        near_limit_record = {
            "targets": ["x" * 100],
            "started_at": 100.0,
            "finished_at": 160.0,
            "status": "failed",
        }
        measured = [{"stage": "test:full", "package": "example/pkg", "peak_bytes": 100 * ci.MIB,
                     "limit_bytes": 512 * ci.MIB, "ratio": 0.2, "source": "wait4_ru_maxrss", "lower_bound": False}]
        tight = ci.render_summary("failure", near_limit_record, [failure], measured, 1, max_bytes=tight_cap)
        self.assertEqual(tight, ci.FALLBACK_SUMMARY)
        self.assertLessEqual(len(tight.encode("utf-8")), tight_cap)
        _assert_balanced_markdown(self, tight)
        # Even a cap smaller than FALLBACK_SUMMARY never slices Markdown mid-string.
        empty_fallback = ci.render_summary("failure", huge_record, [failure], [], 0, max_bytes=64)
        self.assertEqual(empty_fallback, "")
        self.assertLessEqual(len(empty_fallback.encode("utf-8")), 64)
