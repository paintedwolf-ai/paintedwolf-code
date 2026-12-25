"""Verify the unified admission decision path across status, execution, trace, and replay."""

import ast
import importlib.util
import json
import os
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest.mock import patch

import verification_batch as batch
import verification_resources as resources
from verification_lifecycle.admission import (
    can_start_batch,
    decide_operation,
)
from verification_lifecycle.queue_replay import (
    compare,
    replay,
    replay_admissions_snapshot,
    replay_snapshot,
)
from verification_lifecycle.queue_trace import observations, read_trace, read_trace_full

SCRIPTS = Path(__file__).resolve().parents[2]
ROOT = SCRIPTS.parent
_SPEC = importlib.util.spec_from_file_location("test_execution_admission", SCRIPTS / "test-execution.py")
execution = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(execution)


def _request_descriptor(name, admission, compatibility="compat-a", queued_at=10.0):
    return {
        "kind": "request",
        "name": name,
        "state": "queued",
        "queued_at": queued_at,
        "compatibility": compatibility,
        "admissions": [admission],
        "admission": admission,
        "plan": {"names": [name], "stages": []},
    }


def _assert_legacy_changes_valid(lines):
    """Validate a trace using the strict pre-extension changes-only rules."""
    header = json.loads(lines[0])
    assert header.get("version") == 1 and type(header.get("capacity")) is int and header["capacity"] >= 1
    seen = set()
    for line in lines[1:]:
        row = json.loads(line)
        for key, entry in row["changes"].items():
            if key == "paused":
                assert type(entry) is bool
            elif entry is None:
                assert key in seen
            else:
                assert key.endswith((".lease", ".resource")), f"unexpected key in changes: {key}"
                assert type(entry.get("workers")) is int and entry["workers"] > 0
                assert key in (entry["ticket"] + ".lease", entry["ticket"] + ".resource")
                seen.add(key)


class UnifiedAdmissionDecisionTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="admission-decision-")
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.queue = execution.Queue(self.root / "queue", self.root / "history")

    def test_status_is_read_only_and_exposes_host_admission_fields(self):
        before = set(self.queue.root.iterdir())
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}):
            status = batch.status_details(self.queue)
        after = {p for p in self.queue.root.iterdir() if p.name != "queue.lock"}
        self.assertEqual(before - {self.queue.root / "queue.lock"}, after)
        self.assertIn("sampled_at", status)
        self.assertIn("sampled_monotonic", status)
        self.assertIn("scheduler_revision", status)
        self.assertEqual(status["capacity"]["workers"], 12)
        self.assertEqual(status["capacity"]["reserved"], 0)
        self.assertEqual(status["capacity"]["available"], 12)
        self.assertEqual(status["capacity"]["active_batches"], 0)
        self.assertEqual(status["capacity"]["batch_limit"], 8)
        self.assertIn("memory_total_mib", status["capacity"])
        self.assertIn("available_memory_mib", status["capacity"])
        self.assertEqual(status["backlog"], {
            "queued_requests": 0,
            "queued_stages": 0,
            "active_batches": 0,
            "batch_limit": 8,
        })

    def test_decide_operation_works_with_default_capacity_and_no_snapshot(self):
        candidate = {"ticket": "q1", "name": "test:digest", "state": "queued",
                     "locks": ["go"], "shared_locks": ["go"], "workers": 4, "floor": 2, "order": 2}
        running = [{"ticket": "r1", "name": "lint:full", "state": "running",
                    "locks": ["lint"], "shared_locks": [], "workers": 9, "order": 1}]
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}):
            decision = decide_operation(candidate, running)
        self.assertEqual(decision["admission_state"], "admissible")
        self.assertEqual(decision["planned_grant"], 3)
        self.assertEqual(decision["effective_min"], 2)
        self.assertEqual(decision["requested_max"], 4)
        self.assertEqual(decision["available_workers"], 3)
        self.assertIsNone(decision["first_blocker"])

    def test_capacity_lock_batch_limit_and_capture_blockers_match_across_status_execution_and_replay(self):
        # 1. Capacity blocker: 12 workers full (3 + 6 + 3), queued go request (floor 2, max 6).
        plenty_mem = {"total_mib": 65536, "available_mib": 60000, "reserve_mib": 9831,
                      "budget_mib": 55705, "critical_pressure": False}
        with tempfile.TemporaryDirectory(prefix="admission-cap-") as tmp, \
                patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}), \
                patch("verification_lifecycle.admission.host_memory_mib", return_value=plenty_mem):
            q = execution.Queue(Path(tmp) / "queue", Path(tmp) / "history")
            b1_dir = Path(tmp) / "b1"
            b1_dir.mkdir()
            go_adm = {"locks": ["go"], "shared_locks": ["go"], "workers": 6, "floor": 2, "estimate": None}
            with execution.Lease(q, "batch-1", 12, {"kind": "batch", "state": "running", "phase": "execution",
                                                    "members": [], "directory": str(b1_dir)}) as b1, \
                    resources.Reservation(q, execution.lock_file, b1.entry["ticket"], "coverage:changes",
                                          {"locks": ["go"], "shared_locks": ["go"], "workers": 3}, 12, order=1) as r1, \
                    resources.Reservation(q, execution.lock_file, b1.entry["ticket"], "lint:full",
                                          {"locks": ["lint"], "shared_locks": [], "workers": 6}, 12, order=2) as r2, \
                    resources.Reservation(q, execution.lock_file, b1.entry["ticket"], "arch-lint:changes",
                                          {"locks": ["go"], "shared_locks": ["go"], "workers": 3}, 12, order=3) as r3, \
                    execution.Lease(q, "test:digest", 6, _request_descriptor("test:digest", go_adm)) as req:
                self.assertTrue(r1.try_acquire())
                self.assertTrue(r2.try_acquire())
                self.assertTrue(r3.try_acquire())
                status = batch.status_details(q)
                replayed = replay_snapshot(status["runs"], status["operations"],
                                           capacity_limit=12, now=status["sampled_at"])
                started = can_start_batch(status["runs"], status["operations"], req.entry["ticket"],
                                          capacity_limit=12, now=status["sampled_at"])
                req_status = next(r for r in status["runs"] if r["ticket"] == req.entry["ticket"])
                req_replay = replayed["requests"][req.entry["ticket"]]
                self.assertEqual(started, [])
                self.assertEqual(req_status["admission_state"], "blocked")
                self.assertEqual(req_status["first_blocker"]["kind"], "capacity")
                self.assertEqual(req_status["first_blocker"]["required_workers"], 6)
                self.assertEqual(req_status["first_blocker"]["free_workers"], 0)
                self.assertEqual(req_status["admission_state"], req_replay["admission_state"])
                self.assertEqual(req_status["first_blocker"], req_replay["first_blocker"])
                self.assertEqual(status["backlog"]["queued_requests"], 1)
                self.assertEqual(status["backlog"]["queued_stages"], 0)

        # 2. Lock blocker: exclusive lint lock held, queued lint:full request.
        with tempfile.TemporaryDirectory(prefix="admission-lock-") as tmp, \
                patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}):
            q = execution.Queue(Path(tmp) / "queue", Path(tmp) / "history")
            b1_dir = Path(tmp) / "b1"
            b1_dir.mkdir()
            lint_adm = {"locks": ["lint"], "shared_locks": [], "workers": 6, "estimate": None}
            with execution.Lease(q, "batch-1", 6, {"kind": "batch", "state": "running", "phase": "execution",
                                                   "members": [], "directory": str(b1_dir)}) as b1, \
                    resources.Reservation(q, execution.lock_file, b1.entry["ticket"], "lint:full",
                                          {"locks": ["lint"], "shared_locks": [], "workers": 6}, 12, order=1) as r1, \
                    execution.Lease(q, "lint:fast", 6, _request_descriptor("lint:fast", lint_adm)) as req:
                self.assertTrue(r1.try_acquire())
                status = batch.status_details(q)
                replayed = replay_snapshot(status["runs"], status["operations"],
                                           capacity_limit=12, now=status["sampled_at"])
                started = can_start_batch(status["runs"], status["operations"], req.entry["ticket"],
                                          capacity_limit=12, now=status["sampled_at"])
                req_status = next(r for r in status["runs"] if r["ticket"] == req.entry["ticket"])
                req_replay = replayed["requests"][req.entry["ticket"]]
                self.assertEqual(started, [])
                self.assertEqual(req_status["first_blocker"]["kind"], "lock")
                self.assertEqual(req_status["first_blocker"]["relevant_lock"], "lint")
                self.assertEqual(req_status["first_blocker"]["blocking_ticket"], r1.entry["ticket"])
                self.assertEqual(req_status["first_blocker"], req_replay["first_blocker"])

        # 3. Capture lock blocker: eligible request blocked by active capture holding snapshot lock.
        with tempfile.TemporaryDirectory(prefix="admission-caplock-") as tmp, \
                patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}):
            q = execution.Queue(Path(tmp) / "queue", Path(tmp) / "history")
            b1_dir = Path(tmp) / "b1"
            b1_dir.mkdir()
            go_adm = {"locks": ["go"], "shared_locks": ["go"], "workers": 4, "floor": 2, "estimate": None}
            with execution.Lease(q, "batch-cap", 4, {"kind": "batch", "state": "running", "phase": "capture",
                                                     "members": ["sub-1"], "directory": str(b1_dir)}) as b1, \
                    execution.Lease(q, "test:digest", 4, _request_descriptor("test:digest", go_adm)) as req:
                status = batch.status_details(q)
                replayed = replay_snapshot(status["runs"], status["operations"],
                                           capacity_limit=12, now=status["sampled_at"])
                started = can_start_batch(status["runs"], status["operations"], req.entry["ticket"],
                                          capacity_limit=12, now=status["sampled_at"])
                req_status = next(r for r in status["runs"] if r["ticket"] == req.entry["ticket"])
                req_replay = replayed["requests"][req.entry["ticket"]]
                self.assertEqual(started, [])
                self.assertEqual(req_status["admission_state"], "blocked")
                self.assertEqual(req_status["first_blocker"]["kind"], "capture_lock")
                self.assertEqual(req_status["first_blocker"]["relevant_lock"], "snapshot")
                self.assertEqual(req_status["first_blocker"]["blocking_ticket"], b1.entry["ticket"])
                self.assertEqual(req_status["first_blocker"], req_replay["first_blocker"])

        # 4. Active batch limit blocker: 8 running batches with spare workers available.
        with tempfile.TemporaryDirectory(prefix="admission-batches-") as tmp, \
                patch.dict(os.environ, {"PW_TEST_CAPACITY": "48", "PW_TEST_HOST": "shared"}):
            q = execution.Queue(Path(tmp) / "queue", Path(tmp) / "history")
            go_adm = {"locks": ["go"], "shared_locks": ["go"], "workers": 4, "floor": 2, "estimate": None}
            leases = []
            try:
                for i in range(8):
                    d = Path(tmp) / f"b{i}"
                    d.mkdir()
                    lease = execution.Lease(q, f"batch-{i}", 2, {
                        "kind": "batch", "state": "running", "phase": "execution",
                        "members": [], "directory": str(d),
                    })
                    lease.__enter__()
                    leases.append(lease)
                with execution.Lease(q, "test:digest", 4, _request_descriptor("test:digest", go_adm)) as req:
                    status = batch.status_details(q)
                    replayed = replay_snapshot(status["runs"], status["operations"],
                                               capacity_limit=48, now=status["sampled_at"])
                    started = can_start_batch(status["runs"], status["operations"], req.entry["ticket"],
                                              capacity_limit=48, now=status["sampled_at"])
                    req_status = next(r for r in status["runs"] if r["ticket"] == req.entry["ticket"])
                    req_replay = replayed["requests"][req.entry["ticket"]]
                    self.assertEqual(started, [])
                    self.assertEqual(req_status["admission_state"], "blocked")
                    self.assertEqual(req_status["first_blocker"]["kind"], "batch_limit")
                    self.assertEqual(req_status["first_blocker"]["active_batches"], 8)
                    self.assertEqual(req_status["first_blocker"]["batch_limit"], 8)
                    self.assertEqual(req_status["first_blocker"], req_replay["first_blocker"])
            finally:
                for lease in reversed(leases):
                    lease.__exit__(None, None, None)

    def test_subscriber_waiting_for_capture_and_queued_stage_distinction(self):
        b_dir = self.root / "batch-cap"
        b_dir.mkdir()
        go_adm = {"locks": ["go"], "shared_locks": ["go"], "workers": 4, "floor": 2, "estimate": None}
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}), \
                execution.Lease(self.queue, "test:digest", 4, _request_descriptor("test:digest", go_adm)) as sub, \
                execution.Lease(self.queue, "verification batch", 4, {
                    "kind": "batch", "state": "running", "phase": "capture",
                    "members": [sub.entry["ticket"]], "directory": str(b_dir),
                }) as b_lease, \
                resources.Reservation(self.queue, execution.lock_file, b_lease.entry["ticket"], "budgets",
                                      {"locks": ["go"], "shared_locks": ["go"], "workers": 2}, 12, order=2) as stage_q:
            (self.queue.root / (sub.entry["ticket"] + ".batch.json")).write_text(
                json.dumps({"directory": str(b_dir), "ticket": b_lease.entry["ticket"]}))
            status = batch.status_details(self.queue)
            sub_row = next(r for r in status["runs"] if r["ticket"] == sub.entry["ticket"])
            self.assertEqual(sub_row["state"], "sharing")
            self.assertEqual(sub_row["admission_state"], "capturing")
            self.assertEqual(status["backlog"]["queued_requests"], 0)
            self.assertEqual(status["backlog"]["queued_stages"], 1)
            ops_by_ticket = {op["ticket"]: op for op in status["operations"]}
            self.assertEqual(ops_by_ticket[b_lease.entry["ticket"]]["scope"], "capture")
            self.assertEqual(ops_by_ticket[stage_q.entry["ticket"]]["scope"], "stage")
            self.assertEqual(ops_by_ticket[stage_q.entry["ticket"]]["effective_min"], 2)
            self.assertEqual(ops_by_ticket[stage_q.entry["ticket"]]["requested_max"], 2)
            self.assertIsNone(ops_by_ticket[stage_q.entry["ticket"]]["current_grant"])

    def test_paused_queue_does_not_mark_running_batch_stages_as_paused(self):
        b_dir = self.root / "batch-paused"
        b_dir.mkdir()
        go_adm = {"locks": ["go"], "shared_locks": ["go"], "workers": 4, "floor": 2, "estimate": None}
        self.queue.pause("maintenance")
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}), \
                execution.Lease(self.queue, "verification batch", 6, {
                    "kind": "batch", "state": "running", "phase": "execution",
                    "members": [], "directory": str(b_dir),
                }) as b_lease, \
                resources.Reservation(self.queue, execution.lock_file, b_lease.entry["ticket"], "stage-next",
                                      {"locks": ["go"], "shared_locks": ["go"], "workers": 3}, 12, order=1) as stage_q, \
                execution.Lease(self.queue, "new-req", 4, _request_descriptor("new-req", go_adm)) as req:
            status = batch.status_details(self.queue)
            req_row = next(r for r in status["runs"] if r["ticket"] == req.entry["ticket"])
            op_row = next(op for op in status["operations"] if op["ticket"] == stage_q.entry["ticket"])
            self.assertEqual(req_row["admission_state"], "paused")
            self.assertEqual(op_row["admission_state"], "admissible")
            self.assertIsNone(op_row["first_blocker"])

    def test_shared_batch_and_multiple_subscribers_count_stage_capacity_once(self):
        b_dir = self.root / "batch-shared"
        b_dir.mkdir()
        go_adm = {"locks": ["go"], "shared_locks": ["go"], "workers": 6, "floor": 2, "estimate": None}
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}), \
                execution.Lease(self.queue, "sub-a", 12, _request_descriptor("sub-a", go_adm)) as sub_a, \
                execution.Lease(self.queue, "sub-b", 12, _request_descriptor("sub-b", go_adm)) as sub_b, \
                execution.Lease(self.queue, "verification batch", 12, {
                    "kind": "batch", "state": "running", "phase": "execution",
                    "members": [sub_a.entry["ticket"], sub_b.entry["ticket"]], "directory": str(b_dir),
                }) as b_lease, \
                resources.Reservation(self.queue, execution.lock_file, b_lease.entry["ticket"], "test:digest",
                                      {"locks": ["go"], "shared_locks": ["go"], "workers": 4}, 12, order=1) as stage:
            for sub in (sub_a, sub_b):
                (self.queue.root / (sub.entry["ticket"] + ".batch.json")).write_text(
                    json.dumps({"directory": str(b_dir), "ticket": b_lease.entry["ticket"]}))
            self.assertTrue(stage.try_acquire())
            status = batch.status_details(self.queue)
            # Batch lease (12) + two subscribers (12 each) share one stage reservation (4): reserved is 4.
            self.assertEqual(status["capacity"]["reserved"], 4)
            self.assertEqual(status["capacity"]["available"], 8)
            batch_row = next(r for r in status["runs"] if r["ticket"] == b_lease.entry["ticket"])
            self.assertEqual(batch_row["current_grant"], 4)

    def test_mixed_legacy_and_new_scheduler_entries_coexist_on_one_queue(self):
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}):
            # Legacy invocation lease + reservation missing scheduler_revision, requested_max, effective_min.
            with execution.Lease(self.queue, "legacy-op", 6, {"kind": "invocation", "state": "running"}) as legacy_lease, \
                    resources.Reservation(self.queue, execution.lock_file, legacy_lease.entry["ticket"], "legacy-op",
                                          {"locks": ["go"], "shared_locks": ["go"], "workers": 6}, 12, order=1) as legacy_res:
                legacy_lease.entry.pop("scheduler_revision", None)
                legacy_lease.write()
                self.assertTrue(legacy_res.try_acquire())
                legacy_res.entry.pop("requested_max", None)
                legacy_res.entry.pop("effective_min", None)
                legacy_res.write()

                # Legacy request with only `admission` (no `admissions` list) and new request alongside it.
                legacy_req_desc = {
                    "kind": "request",
                    "name": "legacy-req",
                    "state": "queued",
                    "queued_at": 5.0,
                    "compatibility": "legacy-compat",
                    "admission": {"locks": ["lint"], "shared_locks": [], "workers": 6},
                }
                new_adm = {"locks": ["go"], "shared_locks": ["go"], "workers": 4, "floor": 2, "estimate": None}
                with execution.Lease(self.queue, "legacy-req", 6, legacy_req_desc) as legacy_req, \
                        execution.Lease(self.queue, "new-req", 4, _request_descriptor("new-req", new_adm, "new-compat", 6.0)) as new_req, \
                        resources.Reservation(self.queue, execution.lock_file, "new-batch", "new-stage",
                                              {"locks": ["go"], "shared_locks": ["go"], "workers": 4, "floor": 2},
                                              12, order=10_000_000_000, flexible=True) as new_res:
                    legacy_req.entry.pop("scheduler_revision", None)
                    legacy_req.write()
                    status = batch.status_details(self.queue)
                    by_ticket = {r["ticket"]: r for r in status["runs"]}
                    self.assertEqual(by_ticket[legacy_lease.entry["ticket"]]["scheduler_revision"], "unknown")
                    self.assertEqual(by_ticket[legacy_req.entry["ticket"]]["admission_state"], "admissible")
                    self.assertEqual(by_ticket[new_req.entry["ticket"]]["admission_state"], "blocked")
                    self.assertEqual(by_ticket[new_req.entry["ticket"]]["first_blocker"]["kind"], "earlier_operation")
                    self.assertEqual(by_ticket[new_req.entry["ticket"]]["first_blocker"]["blocking_ticket"],
                                     legacy_req.entry["ticket"])
                    self.assertEqual(
                        can_start_batch(status["runs"], status["operations"], legacy_req.entry["ticket"],
                                        capacity_limit=12, now=status["sampled_at"])[0]["ticket"],
                        legacy_req.entry["ticket"],
                    )
                    self.assertTrue(new_res.try_acquire())
                    self.assertEqual(new_res.entry["workers"], 4)

    def test_trace_keeps_assignments_outside_changes_for_older_readers_and_replay_separates_phases(self):
        # Trace observation puts assignments in additive top-level field (not `changes`) and omits directory.
        with tempfile.TemporaryDirectory(prefix="admission-trace-") as tmp:
            root = Path(tmp)
            (root / "req-1.lease").write_text(json.dumps({
                "kind": "request", "ticket": "req-1", "state": "queued", "name": "test:digest",
                "queued_at": 99.0, "workers": 4,
                "admissions": [{"workers": 4, "locks": ["go"]}],
                "plan": {"stages": []},
            }))
            (root / "req-1.batch.json").write_text(json.dumps({"ticket": "batch-1", "directory": "/secret/path"}))
            with patch("verification_lifecycle.queue_trace.time.monotonic", side_effect=[10.0, 10.0, 11.0]), \
                    patch("verification_lifecycle.queue_trace.time.time", side_effect=[100.0, 101.0]), \
                    patch("verification_lifecycle.queue_trace.time.sleep"):
                rows = list(observations(root, 1.0, include_pressure=True))
            self.assertNotIn("req-1.batch.json", rows[0]["changes"])
            self.assertEqual(rows[0]["assignments"]["req-1.batch.json"], {"ticket": "batch-1"})
            self.assertEqual(rows[0]["monotonic_delta"], 0.0)
            self.assertEqual(rows[1]["monotonic_delta"], 1.0)
            recorded_lines = [json.dumps({"version": 1, "capacity": 4}), *(json.dumps(r) for r in rows)]
            # Older changes-only readers accept the recorded trace cleanly.
            _assert_legacy_changes_valid(recorded_lines)
            read_trace(recorded_lines)

        # Replay separates source_preparation, lock_wait, execution, and collection per request.
        lines = [
            json.dumps({"version": 1, "capacity": 4, "batch_limit": 8}),
            json.dumps({"at": 1.0, "monotonic_delta": 0.0, "pressure": {"available_memory_mib": 16384},
                        "changes": {
                            "busy.resource": {"ticket": "busy", "batch": "b0", "name": "lint:full", "state": "running",
                                              "workers": 2, "locks": ["lint"], "shared_locks": [], "order": 1,
                                              "started_at": 0.5},
                        }}),
            json.dumps({"at": 2.0, "monotonic_delta": 1.0, "changes": {
                "a.lease": {"kind": "request", "ticket": "a", "state": "queued", "name": "lint:fast",
                            "queued_at": 2.0, "workers": 2,
                            "admissions": [{"workers": 2, "locks": ["lint"], "shared_locks": []}]},
                "b.lease": {"kind": "request", "ticket": "b", "state": "queued", "name": "lint:fast",
                            "queued_at": 2.0, "workers": 2,
                            "admissions": [{"workers": 2, "locks": ["lint"], "shared_locks": []}]},
            }}),
            json.dumps({"at": 5.0, "monotonic_delta": 4.0, "changes": {
                "busy.resource": None,
                "grp.lease": {"kind": "batch", "ticket": "grp", "name": "verification batch",
                              "members": ["a", "b"], "workers": 2, "queued_at": 2.0, "started_at": 5.0,
                              "phase": "capture", "state": "running"},
            }, "assignments": {
                "a.batch.json": {"ticket": "grp"},
                "b.batch.json": {"ticket": "grp"},
            }}),
            json.dumps({"at": 6.0, "monotonic_delta": 5.0, "changes": {
                "grp.lease": {"kind": "batch", "ticket": "grp", "name": "verification batch",
                              "members": ["a", "b"], "workers": 2, "queued_at": 2.0, "started_at": 5.0,
                              "phase": "execution", "state": "running"},
                "st.resource": {"ticket": "st", "batch": "grp", "name": "lint:fast", "state": "queued",
                                "workers": 2, "locks": ["lint"], "shared_locks": [], "order": 2},
            }}),
            json.dumps({"at": 6.0, "monotonic_delta": 5.0, "changes": {
                "st.resource": {"ticket": "st", "batch": "grp", "name": "lint:fast", "state": "running",
                                "workers": 2, "locks": ["lint"], "shared_locks": [], "order": 2,
                                "started_at": 6.0},
            }}),
            json.dumps({"at": 10.0, "monotonic_delta": 9.0, "changes": {"st.resource": None}}),
            json.dumps({"at": 11.0, "monotonic_delta": 10.0, "changes": {
                "a.lease": None, "b.lease": None, "grp.lease": None,
            }, "assignments": {
                "a.batch.json": None, "b.batch.json": None,
            }}),
        ]
        _assert_legacy_changes_valid(lines)
        header, _, _, _, pressure = read_trace_full(lines)
        self.assertEqual(header["batch_limit"], 8)
        self.assertEqual(pressure, [(1.0, {"available_memory_mib": 16384})])
        with patch("verification_resources.capacity"), patch("verification_batch.blocked_reason"):
            projected = replay(lines)
        self.assertEqual(sorted(projected.keys()), ["a", "b"])
        for ticket in ("a", "b"):
            row = projected[ticket]
            self.assertEqual(row["first_blocker"]["kind"], "lock")
            self.assertEqual(row["phases"]["lock_wait"], 3.0)
            self.assertEqual(row["phases"]["source_preparation"], 1.0)
            self.assertEqual(row["phases"]["queue_wait"], 4.0)
            self.assertEqual(row["phases"]["execution"], 4.0)
            self.assertEqual(row["phases"]["collection"], 1.0)

        # Validation rejects path leakage in assignment records and decreasing monotonic_delta.
        bad_assignment = [
            json.dumps({"version": 1, "capacity": 4}),
            json.dumps({"at": 1.0, "changes": {}, "assignments": {"a.batch.json": {"ticket": "b", "directory": "/abs"}}}),
            json.dumps({"at": 2.0, "changes": {}}),
        ]
        with self.assertRaises(ValueError):
            read_trace(bad_assignment)
        bad_mono = [
            json.dumps({"version": 1, "capacity": 4}),
            json.dumps({"at": 1.0, "monotonic_delta": 2.0, "changes": {}}),
            json.dumps({"at": 2.0, "monotonic_delta": 1.0, "changes": {}}),
        ]
        with self.assertRaises(ValueError):
            read_trace(bad_mono)

    def test_compare_uses_older_checkout_batch_prefix_when_admission_module_is_absent(self):
        # Construct a minimal legacy checkout without verification_lifecycle/admission.py whose
        # batch_prefix blocks all new batches, proving compare() does not fall through to the new admission.py.
        with tempfile.TemporaryDirectory(prefix="admission-compare-") as tmp:
            legacy_root = Path(tmp) / "legacy"
            legacy_scripts = legacy_root / "scripts"
            shutil.copytree(SCRIPTS, legacy_scripts, ignore=shutil.ignore_patterns("__pycache__", "verification_tests"))
            (legacy_scripts / "verification_lifecycle" / "admission.py").unlink()
            (legacy_scripts / "verification_batch.py").write_text(
                "blocked_reason = None\n"
                "def batch_prefix(entries, operations):\n"
                "    return []\n",
                encoding="utf-8",
            )
            batch_row = {"kind": "batch", "name": "verification batch", "ticket": "grp", "members": ["a"],
                         "workers": 2, "queued_at": 1.0, "started_at": 2.0, "phase": "capture", "state": "running"}
            stage_row = {"ticket": "r", "batch": "grp", "name": "one", "state": "queued",
                         "workers": 2, "locks": ["go"]}
            trace_path = Path(tmp) / "trace.jsonl"
            trace_path.write_text("\n".join([
                json.dumps({"version": 1, "capacity": 4}),
                json.dumps({"at": 1.0, "changes": {
                    "a.lease": {"kind": "request", "ticket": "a", "state": "queued", "name": "one",
                                "queued_at": 1.0, "workers": 2, "admissions": [{"workers": 2, "locks": ["go"]}]},
                }}),
                json.dumps({"at": 2.0, "changes": {"grp.lease": batch_row}}),
                json.dumps({"at": 3.0, "changes": {
                    "grp.lease": dict(batch_row, phase="execution"),
                    "r.resource": stage_row,
                }}),
                json.dumps({"at": 4.0, "changes": {"r.resource": dict(stage_row, state="running", started_at=4.0)}}),
                json.dumps({"at": 6.0, "changes": {"r.resource": None, "a.lease": None, "grp.lease": None}}),
            ]), encoding="utf-8")
            rows = list(compare(trace_path, [legacy_root, ROOT]))
            self.assertEqual(len(rows), 1)
            # Legacy checkout blocked capture (before=None), while current checkout admitted it (after=2.0).
            self.assertIsNone(rows[0]["before"])
            self.assertIsNotNone(rows[0]["after"])

    def test_replay_admissions_snapshot_reproduces_capacity_lock_and_batch_limit(self):
        cap_host = {
            "capacity": {"workers": 12, "reserved": 12, "available": 0},
            "operations": [
                {"name": "coverage:changes", "state": "running", "workers": 3, "requested_max": 6,
                 "locks": ["go"], "shared_locks": ["go"]},
                {"name": "lint:full", "state": "running", "workers": 6, "requested_max": 6,
                 "locks": ["lint"], "shared_locks": []},
                {"name": "arch-lint:changes", "state": "running", "workers": 3, "requested_max": 6,
                 "locks": ["go"], "shared_locks": ["go"]},
            ],
            "requests": [{"admission": {"locks": ["go"], "shared_locks": ["go"], "workers": 6, "floor": 2}}],
        }
        res_cap = replay_admissions_snapshot(cap_host, now=100.0)
        self.assertEqual(res_cap["requests"]["req-0"]["first_blocker"]["kind"], "capacity")

        lock_host = {
            "capacity": {"workers": 12, "reserved": 6, "available": 6},
            "operations": [
                {"name": "lint:full", "state": "running", "workers": 6, "requested_max": 6,
                 "locks": ["lint"], "shared_locks": []},
            ],
            "requests": [{"admission": {"locks": ["lint"], "shared_locks": [], "workers": 6}}],
        }
        res_lock = replay_admissions_snapshot(lock_host, now=100.0)
        self.assertEqual(res_lock["requests"]["req-0"]["first_blocker"]["kind"], "lock")
        self.assertEqual(res_lock["requests"]["req-0"]["first_blocker"]["relevant_lock"], "lint")

        batch_host = {
            "capacity": {"workers": 48, "reserved": 16, "available": 32},
            "operations": [
                {"name": "test:digest", "state": "running", "workers": 2, "requested_max": 24,
                 "locks": ["go"], "shared_locks": ["go"]}
                for _ in range(8)
            ],
            "requests": [{"admission": {"locks": ["go"], "shared_locks": ["go"], "workers": 24, "floor": 2}}],
        }
        res_batch = replay_admissions_snapshot(batch_host, now=100.0)
        self.assertEqual(res_batch["requests"]["req-0"]["first_blocker"]["kind"], "batch_limit")
        self.assertEqual(res_batch["requests"]["req-0"]["first_blocker"]["active_batches"], 8)
        self.assertEqual(res_batch["requests"]["req-0"]["first_blocker"]["batch_limit"], 8)

    def test_single_source_of_truth_admission_invariant(self):
        """Structural invariant: execution, status, and replay route admission through admission.py."""
        def _parse(path):
            return ast.parse(path.read_text(encoding="utf-8"), filename=str(path))

        def _func_calls(tree, func_name, *, class_name=None):
            node = None
            if class_name is None:
                node = next(n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name == func_name)
            else:
                cls = next(n for n in tree.body if isinstance(n, ast.ClassDef) and n.name == class_name)
                node = next(n for n in cls.body if isinstance(n, ast.FunctionDef) and n.name == func_name)
            calls = set()
            for child in ast.walk(node):
                if isinstance(child, ast.Call):
                    if isinstance(child.func, ast.Name):
                        calls.add(child.func.id)
                    elif isinstance(child.func, ast.Attribute):
                        calls.add(child.func.attr)
            return calls

        admission_tree = _parse(SCRIPTS / "verification_lifecycle" / "admission.py")
        declared_funcs = {n.name for n in admission_tree.body if isinstance(n, ast.FunctionDef)}
        for required in ("batch_limit", "memory_context", "check_schedulable", "check_memory_fit",
                         "choose_grant", "plan_batch_prefix", "can_start_batch", "can_start_capture",
                         "decide_operation", "decide_request", "host_snapshot"):
            self.assertIn(required, declared_funcs)

        # verification_batch.py must derive MAX_ACTIVE_BATCHES from admission.py and route through it.
        batch_tree = _parse(SCRIPTS / "verification_batch.py")
        for stmt in batch_tree.body:
            if isinstance(stmt, ast.Assign):
                for target in stmt.targets:
                    if isinstance(target, ast.Name) and target.id == "MAX_ACTIVE_BATCHES":
                        self.assertIsInstance(stmt.value, ast.Name)
                        self.assertEqual(stmt.value.id, "DEFAULT_MAX_ACTIVE_BATCHES")
        self.assertIn("plan_batch_prefix", _func_calls(batch_tree, "batch_prefix"))
        status_calls = _func_calls(batch_tree, "status_details")
        self.assertTrue({"host_snapshot", "decide_operation", "decide_request"}.issubset(status_calls))
        self.assertNotIn("explain_block", status_calls)
        subscribe_calls = _func_calls(batch_tree, "subscribe")
        self.assertTrue({"batch_prefix", "can_start_capture", "check_schedulable"}.issubset(subscribe_calls))
        self.assertNotIn("blocked_reason", subscribe_calls)

        # verification_resources.py Reservation.try_acquire must route through decide_operation.
        res_tree = _parse(SCRIPTS / "verification_resources.py")
        try_acq_calls = _func_calls(res_tree, "try_acquire", class_name="Reservation")
        self.assertIn("decide_operation", try_acq_calls)
        self.assertNotIn("blocked_reason", try_acq_calls)
        self.assertNotIn("allocated", try_acq_calls)

        # verification_execute.py Executor.next_stages must route through decide_operation.
        exec_tree = _parse(SCRIPTS / "verification_execute.py")
        next_stage_calls = _func_calls(exec_tree, "next_stages", class_name="Executor")
        self.assertIn("decide_operation", next_stage_calls)
        self.assertNotIn("blocked_reason", next_stage_calls)
        self.assertNotIn("allocated", next_stage_calls)

        # test-execution.py Lease.acquire and run must route through admission.py.
        runner_tree = _parse(SCRIPTS / "test-execution.py")
        lease_acq_calls = _func_calls(runner_tree, "acquire", class_name="Lease")
        self.assertIn("decide_operation", lease_acq_calls)
        self.assertNotIn("blocked_reason", lease_acq_calls)
        run_calls = _func_calls(runner_tree, "run")
        self.assertIn("check_schedulable", run_calls)

        # queue_replay.py must isolate target checkout's admission.py and route through it when present.
        replay_tree = _parse(SCRIPTS / "verification_lifecycle" / "queue_replay.py")
        replay_calls = _func_calls(replay_tree, "replay")
        self.assertTrue({"_target_admission_module", "plan_batch_prefix",
                         "decide_request", "decide_operation"}.issubset(replay_calls))


if __name__ == "__main__":
    unittest.main()
