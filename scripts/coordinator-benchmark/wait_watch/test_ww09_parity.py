"""Unit tests for WW09 mode-parity metrics extraction and comparison."""
from __future__ import annotations

from contextlib import closing, redirect_stdout
import io
import json
import pathlib
import sqlite3
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

BENCHMARK_DIR = pathlib.Path(__file__).resolve().parent.parent
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))

from capture_storage import ledger_path
from wait_watch import suite_ww09_parity as suite  # noqa: E402
from wait_watch.suite_ww09_parity import compare_parity_runs, extract_parity_metrics  # noqa: E402


def _sample_bundle(run_id: str, *, presentations: int = 1, verdict: str = "pass") -> dict:
    return {
        "run_id": run_id,
        "checker_verdict": {"verdict": verdict, "defect_codes": [] if verdict == "pass" else ["D1"]},
        "observers": {
            "source": {
                "events": [{"seq": 1}, {"seq": 2}],
                "facts": {
                    "phase_records": [
                        {"phase": "process_report_published", "handle": "bg-1"},
                    ]
                },
            },
            "storage": {
                "counts": {
                    "watch_presentation_claims": 1,
                    "watch_deliveries": 1,
                    "watch_registrations": 1,
                    "wait_leases": 1,
                    "invocation_receipts": 2,
                },
                "tables": {"wait_leases": [{"status": "settled"}]},
            },
            "admission": {"events": [{"turn": 1}]},
            "rendered_input": {
                "new_model_presentation_count": presentations,
                "history_reread_count": 0,
                "delivery_receipt_count": 1,
            },
        },
    }


class TestWW09ModeParity(unittest.TestCase):
    def test_identical_off_and_on_runs_pass(self) -> None:
        off = _sample_bundle("run-off")
        on = _sample_bundle("run-on")
        res = compare_parity_runs(
            "c01-fast-exit",
            off,
            on,
            {"exists": False, "line_count": 0, "contradictions": 0, "overflows": 0, "parse_errors": 0},
            {"exists": False, "line_count": 0, "contradictions": 0, "overflows": 0, "parse_errors": 0},
        )
        self.assertTrue(res["passed"], res)
        self.assertEqual(res["mismatches"], [])
        self.assertEqual(extract_parity_metrics(off), extract_parity_metrics(on))

    def test_count_divergence_fails_parity(self) -> None:
        off = _sample_bundle("run-off", presentations=1)
        on = _sample_bundle("run-on", presentations=2)
        res = compare_parity_runs(
            "c01-parked-exit",
            off,
            on,
            {"exists": False, "line_count": 0, "contradictions": 0, "overflows": 0, "parse_errors": 0},
            {"exists": False, "line_count": 0, "contradictions": 0, "overflows": 0, "parse_errors": 0},
        )
        self.assertFalse(res["passed"])
        metrics = [m["metric"] for m in res["mismatches"]]
        self.assertIn("new_model_presentation_count", metrics)

    def test_disabled_writing_file_or_enabled_contradiction_fails(self) -> None:
        off = _sample_bundle("run-off")
        on = _sample_bundle("run-on")
        res = compare_parity_runs(
            "c01-fast-exit",
            off,
            on,
            {"exists": True, "line_count": 1, "contradictions": 0, "overflows": 0, "parse_errors": 0},
            {"exists": True, "line_count": 1, "contradictions": 1, "overflows": 0, "parse_errors": 0},
        )
        self.assertFalse(res["passed"])
        metrics = [m["metric"] for m in res["mismatches"]]
        self.assertIn("disabled_mode_wrote_diag_file", metrics)
        self.assertIn("enabled_diag_contradictions", metrics)


    def test_source_event_count_is_informational_only(self) -> None:
        off = _sample_bundle("run-off")
        on = _sample_bundle("run-on")
        on["observers"]["source"]["events"].append({"seq": 3, "kind": "process_exited"})
        res = compare_parity_runs(
            "c01-fast-exit",
            off,
            on,
            {"exists": False, "line_count": 0, "contradictions": 0, "overflows": 0, "parse_errors": 0},
            {"exists": False, "line_count": 0, "contradictions": 0, "overflows": 0, "parse_errors": 0},
        )
        self.assertTrue(res["passed"], res)
        self.assertEqual(res["mismatches"], [])
        self.assertEqual(res["disabled"]["informational"]["source_event_count"], 2)
        self.assertEqual(res["enabled"]["informational"]["source_event_count"], 3)

    def test_collect_and_ambient_wake_delivery_counts_enforced(self) -> None:
        off = _sample_bundle("run-off")
        on = _sample_bundle("run-on")
        off["observers"]["storage"]["tables"]["watch_deliveries"] = [
            {"destination_kind": "ambient_wake", "state": "committed"},
        ]
        on["observers"]["storage"]["tables"]["watch_deliveries"] = []
        res = compare_parity_runs(
            "ww09-watch-ambient-wake",
            off,
            on,
            {"exists": False, "line_count": 0, "contradictions": 0, "overflows": 0, "parse_errors": 0},
            {"exists": False, "line_count": 0, "contradictions": 0, "overflows": 0, "parse_errors": 0},
        )
        self.assertFalse(res["passed"])
        metrics = [m["metric"] for m in res["mismatches"]]
        self.assertIn("committed_ambient_wake_deliveries", metrics)


class WatchBoundaryControls(unittest.TestCase):
    def test_ambient_wake_requires_structured_progress_before_release(self):
        for outcome in ("completed", "rejected"):
            with self.subTest(outcome=outcome), tempfile.TemporaryDirectory() as temp:
                root = pathlib.Path(temp)
                case = "ww09-watch-ambient-wake"
                gate = root / "project" / ".ww09-barrier"
                database = ledger_path(root / "app")
                database.parent.mkdir(parents=True)
                with closing(sqlite3.connect(database)) as db:
                    db.executescript(
                        "CREATE TABLE prompt_submissions(session_id TEXT, status TEXT);"
                        "INSERT INTO prompt_submissions VALUES('sid', 'running');"
                        "CREATE TABLE watch_deliveries(session_id TEXT, destination_kind TEXT, state TEXT);"
                    )
                    app = Mock(process=None)
                    driver = Mock()
                    driver.send_calls.return_value = ({}, [("progress", {"outcome": outcome})])
                    driver.call_watch.return_value = ("watch", {}, {"watch_id": "w1"})
                    driver.await_pending.side_effect = lambda phase: {"phase": phase}

                    def launch(*_args, **_kwargs):
                        (gate / "reached").write_text('{"pid": 123}', encoding="utf-8")
                        return "command", {}, "bg-1"

                    def finish(request, _text):
                        if request["phase"] == "ww09.wake.finish_registration_turn":
                            self.assertFalse((gate / "release").exists())
                            db.execute("UPDATE prompt_submissions SET status='completed'")
                        else:
                            self.assertTrue((gate / "release").is_file())
                            db.execute("INSERT INTO watch_deliveries VALUES('sid', 'ambient_wake', 'committed')")
                        db.commit()

                    driver.call_command.side_effect = launch
                    driver.finish_turn.side_effect = finish
                    with patch.object(suite, "_make_diag_app_factory", return_value=lambda _directory: app), \
                            patch.object(suite, "SSECollector"), \
                            patch.object(suite, "create_isolated_session", return_value=("sid", "", "", "")), \
                            patch.object(suite, "WaitWatchDriver", return_value=driver):
                        bundle = suite.run_watch_boundary_case(
                            case, root, diag_enabled=True, diag_file=root / "watch.jsonl", timeout_s=0.1,
                        )

                driver.send_calls.assert_called_once_with(
                    [{"name": "update_progress", "args": {
                        "replace": [{"label": f"Run WW09 {case} watch parity check", "state": "done"}],
                    }}],
                    phase="ww09.wake.complete_progress",
                )
                app.close.assert_called_once_with(cleanup=False)
                if outcome == "completed":
                    self.assertEqual(bundle["checker_verdict"]["verdict"], "pass")
                    self.assertEqual(extract_parity_metrics(bundle)["committed_ambient_wake_deliveries"], 1)
                else:
                    driver.finish_turn.assert_not_called()
                    self.assertFalse((gate / "release").exists())
                    self.assertEqual(bundle["checker_verdict"]["verdict"], "fail")
                    self.assertIn("progress did not complete", bundle["checker_verdict"]["defect_codes"][0])

    def test_direct_wait_parity_uses_the_selected_engine_in_both_modes(self):
        with tempfile.TemporaryDirectory() as temp:
            root = pathlib.Path(temp)
            binary = root / "explicit-engine"
            starts = []

            def application(directory):
                starts.append((
                    suite.smoke.engine_path(root),
                    suite.smoke.application_environment()["LYCAON_DEV_WATCH_DIAGNOSTICS"],
                ))
                return directory

            def run(_case, directory, *, engine_bin, app_factory, **_kwargs):
                self.assertEqual(engine_bin, binary)
                app_factory(directory)
                return _sample_bundle(directory.name)

            with patch.object(suite, "resolve_engine_binary", return_value=(binary, "explicit")), \
                    patch.object(suite, "WaitWatchApplication", side_effect=application), \
                    patch.object(suite, "run_case", side_effect=run):
                report = suite.run_parity_suite(root, cases=("c01-fast-exit",), engine_bin=binary)
            self.assertTrue(report["all_passed"])
            self.assertEqual(starts, [(binary, "0"), (binary, "1")])

    def test_parity_cli_retains_exact_diagnostic_mode_failures(self):
        case = "ww09-watch-collect"
        with tempfile.TemporaryDirectory() as temp, redirect_stdout(io.StringIO()):
            root = pathlib.Path(temp)

            def run(target, directory, *, diag_enabled, diag_file, **_kwargs):
                self.assertEqual(target, case)
                self.assertEqual(directory.name, "enabled" if diag_enabled else "disabled")
                if diag_enabled:
                    directory.mkdir(parents=True)
                    diag_file.write_text('{"disposition":"overflow"}\ninvalid JSON\n', encoding="utf-8")
                return _sample_bundle(directory.name)

            with patch.object(suite, "run_watch_boundary_case", side_effect=run):
                self.assertEqual(suite.main(["--out", temp, "--cases", case]), 1)
            report = json.loads((root / "ww09-mode-parity-report.json").read_text())
            self.assertFalse(report["all_passed"])
            self.assertEqual(report["cases"], [case])
            result, = report["results"]
            self.assertEqual(
                {m["metric"] for m in result["mismatches"]},
                {"enabled_diag_overflows", "enabled_diag_parse_errors"},
            )


if __name__ == "__main__":
    unittest.main()
