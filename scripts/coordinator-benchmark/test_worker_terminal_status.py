"""Tests for typed-field and declared-vocabulary oracle behavior across benchmark suites."""

from __future__ import annotations

from contextlib import closing
import json
import pathlib
import sqlite3
import sys
import tempfile
import unittest
from types import SimpleNamespace
from unittest.mock import patch

BENCH_DIR = pathlib.Path(__file__).resolve().parent
SCRIPTS_DIR = BENCH_DIR.parent
for d in (str(BENCH_DIR), str(SCRIPTS_DIR)):
    if d not in sys.path:
        sys.path.insert(0, d)

import vocab_catalog
import focused_evidence
import ledger
import orchestration_evidence
import provider_checks
import recovery
import report
import sampling
import scheduler
import smoke_workers
from grounding.friction_probe import probe_store_db, probe_worker_report_refusals
from wea import fixtures_net, observers, replay, tb08_confinement
from wait_watch import suite_ww06
from catalog_feed_search import driver_adapters
from catalog_feed_search.families import cf09_presentation


class WorkerTerminalStatusTests(unittest.TestCase):
    def observe_child(self, app, job):
        with tempfile.TemporaryDirectory() as directory:
            path = pathlib.Path(directory) / "store.db"
            with closing(sqlite3.connect(path)) as db, db:
                db.execute("CREATE TABLE worker_jobs(id TEXT, child_session_id TEXT, status TEXT, error TEXT, failure_json TEXT)")
                db.execute("INSERT INTO worker_jobs VALUES(:id, :child_session_id, :status, '', '')", job)
            return observers.wait_child_session(app, path, job["id"], "root")

    def test_every_declared_worker_status_in_resolved_and_scripted_checks(self) -> None:
        all_statuses = vocab_catalog.load_wire_enum_set("WorkerStatus")
        terminal = vocab_catalog.worker_terminal_statuses()
        canceled = vocab_catalog.worker_canceled_status()
        self.assertEqual(canceled, "canceled")

        for status in all_statuses:
            with self.subTest(worker_status=status):
                job = {
                    "id": f"job-{status}",
                    "child_session_id": f"child-{status}",
                    "status": status,
                    "mode": "read",
                    "merge_status": "",
                    "paths": [],
                }
                facts = {"sessions": [{"id": "root", "messages": []}], "effects": [], "jobs": [job]}
                with patch.object(ledger, "read", return_value=facts), patch.object(
                    ledger, "jobs", return_value=[job]
                ):
                    checks = orchestration_evidence.worker_checks(
                        pathlib.Path("/tmp"),
                        {"id": "other-case", "session_id": "root"},
                        routed_workers={f"child-{status}"},
                        test_paths=set(),
                    )
                resolved = next(c for c in checks if c["id"] == "resolved-worker-jobs")
                self.assertEqual(resolved["passed"], status in terminal)

                # Only a terminal job or a held question should stop polling.
                app = SimpleNamespace(wait_for=lambda observe, label, session: observe())
                with patch.object(smoke_workers, "job_row", return_value=job):
                    observed = smoke_workers.settled(app, "root", job["id"], {status})
                    if status in terminal or status == "held":
                        self.assertIs(observed, job)
                        with self.assertRaises(RuntimeError):
                            smoke_workers.settled(app, "root", job["id"], set())
                    else:
                        self.assertIsNone(observed)

                if status in terminal and status != "complete":
                    with self.assertRaises(RuntimeError):
                        self.observe_child(app, job)
                else:
                    self.assertEqual(self.observe_child(app, job), job["child_session_id"])

                # Scripted worker receipt exemption: only declared 'canceled' is exempt when no receipt exists.
                with tempfile.TemporaryDirectory() as tmp:
                    capture = pathlib.Path(tmp)
                    with patch.object(ledger, "read", return_value=facts), patch.object(
                        ledger, "jobs", return_value=[job]
                    ):
                        errs = ledger.scripted_execution_errors(
                            capture,
                            {"session_id": "root", "prepared_overlays": {"overlays": []}},
                            {"setup": {"policy": "scripted"}},
                        )
                    if status == canceled:
                        self.assertEqual(errs, [])
                    else:
                        self.assertEqual(errs, [job["id"]])

    def test_cancelled_misspelling_is_rejected_as_unresolved(self) -> None:
        app = SimpleNamespace(wait_for=lambda observe, label, session: observe())
        job = {
            "id": "job-typo",
            "child_session_id": "child-typo",
            "status": "cancelled",
            "mode": "read",
            "merge_status": "",
            "paths": [],
        }
        with self.assertRaises(ValueError):
            self.observe_child(app, job)
        facts = {"sessions": [{"id": "root", "messages": []}], "effects": [], "jobs": [job]}
        with patch.object(ledger, "read", return_value=facts), patch.object(
            ledger, "jobs", return_value=[job]
        ):
            checks = orchestration_evidence.worker_checks(
                pathlib.Path("/tmp"),
                {"id": "other-case", "session_id": "root"},
                routed_workers={"child-typo"},
                test_paths=set(),
            )
        resolved = next(c for c in checks if c["id"] == "resolved-worker-jobs")
        self.assertFalse(resolved["passed"])


class TypedOracleRegressionTests(unittest.TestCase):
    def test_provider_group_controls_admission_and_cloud_checks(self) -> None:
        providers = [{"id": k, "kind": k, "base_url": f"https://{k}.example"}
                     for k in ("first", "second")]
        models = [{"id": "model", "configuration": {
            "coordinator": {"provider": "first"}, "lite": {"provider": "second"}, "workers": [],
        }}]
        with tempfile.TemporaryDirectory() as tmp, patch.object(
            vocab_catalog, "host_catalog_directory", return_value=pathlib.Path(tmp)
        ):
            catalog = pathlib.Path(tmp) / "provider-kinds.yaml"
            path = pathlib.Path(tmp) / "plan.json"
            for local, cloud in (("first", "second"), ("second", "first")):
                catalog.write_text(
                    f"kinds:\n  {local}: {{picker_group: local}}\n"
                    f"  {cloud}: {{picker_group: cloud}}\n  extra: {{picker_group: custom}}\n"
                )
                policy = scheduler.execution_policy(models, providers, max_active=3)
                limits = {p: r["max_active"] for r in policy["resources"] for p in r["providers"]}
                self.assertEqual(limits, {local: 1, cloud: 3})
                for kind in (local, cloud, "extra"):
                    provider = {"kind": kind, "models": [{"id": "model", "covers": ["replay"]}]}
                    plan = {"schema": 1, "repetitions": 1, "providers": [provider]}
                    path.write_text(json.dumps(plan))
                    if kind == cloud:
                        self.assertEqual(provider_checks.load_plan(path), plan)
                    else:
                        with self.assertRaises(ValueError):
                            provider_checks.load_plan(path)

    def test_report_observed_controls_rejects_unknown_call_kind(self) -> None:
        case = {"session_id": "root"}
        rows = [
            {"call": "prepare", "session_id": "root", "provider_id": "p", "model": "m", "request_controls": [{"a": 1}]},
        ]
        obs = report.observed_controls(case, rows)
        self.assertEqual(obs[0]["role"], "utility")
        with self.assertRaises(ValueError):
            report.observed_controls(
                case,
                [{"call": "mystery_kind", "session_id": "root", "provider_id": "p", "model": "m", "request_controls": []}],
            )

    def test_recovery_and_sampling_use_declared_catalogs(self) -> None:
        self.assertTrue(recovery.availability_failure({"kind": "provider", "code": "provider_rate_limited"}))
        self.assertFalse(recovery.availability_failure({"kind": "provider", "code": "provider_not_found"}))
        self.assertEqual(sampling.family("COMMAND_NOT_ARGV"), "guard:command_surface")

    def test_friction_probe_fails_closed_on_missing_columns(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            db = pathlib.Path(tmp) / "store.db"
            conn = sqlite3.connect(str(db))
            conn.execute("CREATE TABLE messages (id TEXT, session_id TEXT)")
            conn.commit()
            conn.close()
            with self.assertRaises(RuntimeError):
                probe_store_db(db, "s1")
            with self.assertRaises(RuntimeError):
                probe_worker_report_refusals(db, "s1")

    def test_wea_fixtures_replay_and_confinement(self) -> None:
        screened = fixtures_net._screen_headers({"X-Auth-Token": "secret123", "Accept": "application/json"})
        self.assertTrue(screened["X-Auth-Token"].startswith("<redacted:"))
        self.assertEqual(screened["Accept"], "application/json")
        self.assertIn("SANDBOX_TRY_HOST_EXECUTION", tb08_confinement.A09_EXCEPTIONAL_CODES)

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp) / "proj"
            bundle = {"fixture_files": {"../proj-sibling/escape.txt": "bad"}, "baseline_hashes": {}}
            with self.assertRaises(ValueError):
                replay.materialize_fixture(bundle, root)

    def test_wait_watch_and_cf09_typed_checks(self) -> None:
        self.assertEqual(
            suite_ww06._watch_capacity_code({"outcome": "rejected", "codes": ["WATCH_CAPACITY_REACHED"]}),
            "WATCH_CAPACITY_REACHED",
        )
        self.assertEqual(
            suite_ww06._watch_capacity_code({"outcome": "rejected", "codes": ["WATCH_CONDITION_INVALID"]}),
            "",
        )
        self.assertEqual(
            suite_ww06._watch_capacity_code({"outcome": "rejected", "codes": ["WATCH_UNDECLARED_FAKE_CODE"]}),
            "",
        )
        with self.assertRaises(ValueError):
            cf09_presentation.extract_declared_facts({"state": "undeclared_state_xyz"})

        ans = driver_adapters.map_replace_apply_to_answer(
            {"files": [{"root_id": "r1", "path": "a.txt", "applied": False, "skipped": True, "code": "sha_mismatch"}]},
            {"files": [{"root_id": "r1", "path": "a.txt", "sha256": "abc"}]},
            disk_hashes_by_key={("r1", "a.txt"): "def"},
            drifted_keys={("r1", "a.txt")},
        )
        self.assertTrue(ans.files[0].refused_drift)


if __name__ == "__main__":
    unittest.main()
