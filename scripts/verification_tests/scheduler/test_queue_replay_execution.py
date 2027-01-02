"""Exercise queue recording and replay without accessing the machine's queue."""

from contextlib import redirect_stderr, redirect_stdout
import io
import json
import os
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest.mock import patch

from verification_lifecycle.queue_trace import observations, read_trace
from verification_lifecycle.queue_replay import compare, main, prepare, replay


ROOT = Path(__file__).resolve().parents[3]


def request(ticket, name, at):
    return {"kind": "request", "ticket": ticket, "state": "queued", "name": name,
            "queued_at": at, "workers": 4, "admissions": [{"workers": 2, "locks": ["go"]}]}


def stage(ticket, batch, name, workers=2):
    return {"ticket": ticket, "state": "queued", "name": name, "workers": workers,
            "locks": ["go"], "batch": batch}


def trace(*changes):
    return [json.dumps({"version": 1, "capacity": 4}),
            *(json.dumps({"at": at, "changes": rows}) for at, rows in changes)]


def make_differing_checkout(base_dir, patch_admission):
    """Build a minimal isolated checkout copy whose admission policy differs from ROOT."""
    checkout = Path(base_dir) / "other-checkout"
    scripts = checkout / "scripts"
    scripts.mkdir(parents=True)
    for name in ("verification_batch.py", "verification_resources.py", "verification_plan.py", "verification-plan.json"):
        src = ROOT / "scripts" / name
        if src.is_file():
            shutil.copy2(src, scripts / name)
    shutil.copytree(ROOT / "scripts" / "verification_lifecycle", scripts / "verification_lifecycle")
    admission_path = scripts / "verification_lifecycle" / "admission.py"
    admission_path.write_text(patch_admission(admission_path.read_text()))
    return checkout


class QueueReplayTests(unittest.TestCase):
    def test_record_command_reads_the_selected_queue_and_reports_a_withdrawal(self):
        with tempfile.TemporaryDirectory() as directory:
            lease = Path(directory) / "r.resource"
            lease.write_text(json.dumps(stage("r", "a", "waiting")))
            output = io.StringIO()
            with patch.dict(os.environ, PW_TEST_EXECUTION_ROOT=directory), \
                    patch("sys.argv", ["queue-replay", "--record", "1"]), \
                    patch("verification_lifecycle.queue_trace.capacity", return_value=7), \
                    patch("verification_lifecycle.queue_trace.time.monotonic", side_effect=[0, 0, 1]), \
                    patch("verification_lifecycle.queue_trace.time.time", side_effect=[10, 11]), \
                    patch("verification_lifecycle.queue_trace.time.sleep", side_effect=lambda _: lease.unlink()), \
                    redirect_stdout(output):
                main()
            capacity, _, _, events = read_trace(output.getvalue().splitlines())
            self.assertEqual(capacity, 7)
            _, jobs = prepare(events)
            withdrawn, = jobs
            self.assertEqual(withdrawn["ticket"], "r")
            self.assertIsNone(withdrawn["actual"])
            self.assertIsNotNone(withdrawn["end"])
            self.assertEqual(list(Path(directory).iterdir()), [])

    def test_cli_rejects_incomplete_comparisons_and_unbounded_or_mixed_recordings(self):
        for args in ([], ["trace", "a"], ["--record", "inf"], ["--record", "-1"],
                     ["--record", "1", "trace", "a", "b"]):
            with self.subTest(args=args), patch("sys.argv", ["queue-replay", *args]), \
                    redirect_stderr(io.StringIO()), patch("verification_lifecycle.queue_trace.record") as record:
                with self.assertRaises(SystemExit) as error:
                    main()
                self.assertEqual(error.exception.code, 2)
                record.assert_not_called()

    def test_recorder_retains_selectors_and_omits_environment_without_reaping_entries(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            original = request("a", "test:digest", 1)
            original["plan"] = {"stages": [{"kind": "go", "name": "test:digest", "options": [],
                                            "flags": [], "bundled": False, "packages": ["./internal/a"]}]}
            original["environment"] = {"secret": "private"}
            path = root / "a.lease"
            path.write_text(json.dumps(original))
            with patch("verification_lifecycle.queue_trace.time.sleep") as sleep:
                sleep.side_effect = lambda _: (root / "paused.json").touch()
                with patch("verification_lifecycle.queue_trace.time.monotonic", side_effect=[0, 0, 1]):
                    initial, change = observations(root, 1)
            self.assertEqual(json.loads(path.read_text()), original)
            self.assertEqual(set(root.iterdir()), {path, root / "paused.json"})
            recorded = initial["changes"]["a.lease"]
            self.assertEqual(recorded["go"][0]["packages"], ["./internal/a"])
            self.assertNotIn("environment", recorded)
            self.assertNotIn("plan", recorded)
            self.assertEqual(change["changes"], {"paused": True})

    def test_two_checkouts_account_for_shared_batches_and_unstarted_subscribers(self):
        batch = {"kind": "batch", "name": "verification batch", "ticket": "group", "members": ["a", "b"],
                 "workers": 4, "queued_at": 2, "started_at": 4, "phase": "capture", "state": "running"}
        work = stage("r", "group", "one, two")
        lines = trace((1, {"paused": True}), (2, {"a.lease": request("a", "one", 2)}),
                      (3, {"b.lease": request("b", "two", 3)}), (4, {"paused": False, "group.lease": batch}),
                      (5, {"group.lease": dict(batch, phase="execution"), "r.resource": work}),
                      (6, {"r.resource": dict(work, state="running", started_at=6)}),
                      (7, {"c.lease": request("c", "pending", 7)}),
                      (8, {"r.resource": None, "a.lease": None, "b.lease": None, "group.lease": None}))
        with patch("verification_resources.capacity"):
            in_process = replay(lines)
        self.assertEqual({t for t, row in in_process.items() if row["wait"] is not None}, {"a", "b"})
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "sample"
            path.write_text("\n".join(lines))
            # Second checkout refuses batch capture (batch_ceiling=0) so after differs from before.
            blocked_capture = make_differing_checkout(
                directory,
                lambda src: src.replace(
                    "def plan_batch_prefix(",
                    "def _orig_plan_batch_prefix(",
                    1,
                ) + "\ndef plan_batch_prefix(entries, records, *, capacity_limit=None, batch_ceiling=None, now=None):\n"
                    "    return []\n",
            )
            rows = list(compare(path, [ROOT, blocked_capture]))
        self.assertEqual([row["ticket"] for row in rows], ["a", "b", "c"])
        for key in ("observed", "before"):
            self.assertEqual([row[key] is not None for row in rows], [True, True, False])
        self.assertEqual([row["after"] is not None for row in rows], [False, False, False])

    def test_differing_schedulers_diverge_when_an_older_request_is_blocked(self):
        busy = dict(stage("occupied", "active", "work"), state="running", started_at=1, order=1)
        first = dict(stage("r", "a", "wait"), order=2)
        second = dict(stage("s", "b", "independent"), order=3, locks=[])
        subscriber = {"kind": "invocation", "state": "queued", "workers": 2}
        lines = trace((2, {"occupied.resource": busy}),
                      (3, {"a.lease": dict(subscriber, ticket="a", name="wait", queued_at=3), "r.resource": first}),
                      (4, {"b.lease": dict(subscriber, ticket="b", name="independent", queued_at=4),
                           "s.resource": dict(second, state="running", started_at=4)}),
                      (5, {"occupied.resource": None}),
                      (6, {"r.resource": dict(first, state="running", started_at=6)}),
                      (7, {}))
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "sample"
            path.write_text("\n".join(lines))
            # Second checkout enforces strict FIFO (blocks independent 's' behind earlier queued 'r').
            strict_fifo = make_differing_checkout(
                directory,
                lambda src: src.replace(
                    "def decide_operation(",
                    "def _orig_decide_operation(",
                    1,
                ) + "\ndef decide_operation(candidate, records, *, paused=False, capacity_limit=None, snapshot=None, now=None):\n"
                    "    if any(r.get('state') == 'queued' and r.get('order', 0) < candidate.get('order', 0) for r in records):\n"
                    "        return {'admission_state': 'blocked', 'planned_grant': None, 'first_blocker': {'kind': 'earlier_operation'}}\n"
                    "    return _orig_decide_operation(candidate, records, paused=paused, capacity_limit=capacity_limit, snapshot=snapshot, now=now)\n",
            )
            rows = list(compare(path, [ROOT, strict_fifo]))
        for key in ("observed", "before"):
            admitted = sorted(rows, key=lambda row: row["queued_at"] + row[key])
            self.assertEqual([row["ticket"] for row in admitted], ["b", "a"])
        by_ticket = {row["ticket"]: row for row in rows}
        self.assertEqual(by_ticket["b"]["before"], 0)
        self.assertGreater(by_ticket["b"]["after"], by_ticket["b"]["before"])

    def test_release_preserves_admission_and_withdrawal_has_no_runtime(self):
        running = dict(stage("r", "a", "work", 3), admitted_workers=4, state="running", started_at=1)
        lines = trace((2, {"r.resource": running, "q.resource": stage("q", "b", "waiting")}),
                      (3, {"r.resource": dict(running, workers=1)}), (4, {"q.resource": None}))
        _, _, _, events = read_trace(lines)
        _, jobs = prepare(events)
        work, withdrawn = jobs
        self.assertEqual(work["workers"], 4)
        self.assertEqual([width for _, width in work["releases"]], [3, 1])
        self.assertIsNone(withdrawn["actual"])

    def test_only_a_compatible_reservation_can_use_released_workers(self):
        busy = dict(stage("r", "a", "work", 4), state="running", started_at=1, order=1)
        queued = dict(stage("q", "b", "waiting", 3), floor=2, order=2)
        subscriber = {"kind": "invocation", "ticket": "b", "state": "queued", "name": "waiting",
                      "queued_at": 3, "workers": 3}
        for locks, remaining, paused, admitted in (
                ([], 2, False, True), ([], 3, False, False), (["go"], 2, False, False), ([], 2, True, False)):
            with self.subTest(locks=locks, remaining=remaining, paused=paused):
                work = dict(queued, locks=locks)
                lines = trace((2, {"r.resource": busy, "paused": paused}),
                              (3, {"q.resource": work, "b.lease": subscriber}),
                              (4, {"r.resource": dict(busy, workers=remaining)}),
                              (5, {"q.resource": dict(work, state="running", started_at=5, workers=2)}),
                              (6, {}))
                with patch("verification_resources.capacity"):
                    projected = replay(lines)
                self.assertEqual(projected["b"]["wait"] is not None, admitted)

    def test_invalid_records_never_reach_scheduling(self):
        for lines in ([], ["{}"], ["{"], trace((1, {})), trace((2, {}), (1, {})),
                      trace((1, {}), (2, {"a.lease": None})),
                      trace((1, {}), (2, {"paused": 1})),
                      trace((1, {}), (2, {"a.lease": request("b", "a", 2)})),
                      trace((1, {}), (2, {"a.resource": stage("a", "a", "a", 0)}))):
            with self.subTest(lines=lines), self.assertRaises(ValueError):
                read_trace(lines)

    def test_decide_operation_pause_uses_owning_lease_kind(self):
        from verification_lifecycle.admission import decide_operation

        entries = [
            {"kind": "batch", "ticket": "b1", "name": "verification batch", "state": "running",
             "phase": "execution", "workers": 2, "members": ["r1"], "queued_at": 1.0, "started_at": 1.0},
            {"kind": "invocation", "ticket": "inv1", "name": "test:digest", "state": "queued",
             "workers": 1, "queued_at": 2.0},
        ]
        op_batch = {"ticket": "op-batch", "batch": "b1", "name": "test:digest", "state": "queued",
                    "workers": 1, "locks": ["go"], "shared_locks": ["go"], "order": 1}
        op_inv = {"ticket": "op-inv", "batch": "inv1", "name": "test:digest", "state": "queued",
                  "workers": 1, "locks": ["go"], "shared_locks": ["go"], "order": 2}
        ops = [op_batch, op_inv]
        dec_batch = decide_operation(op_batch, ops, capacity_limit=4, paused=True, entries=entries,
                                     dedicated=True, now=5.0)
        dec_inv = decide_operation(op_inv, ops, capacity_limit=4, paused=True, entries=entries,
                                   dedicated=True, now=5.0)
        self.assertEqual(dec_batch["admission_state"], "admissible")
        self.assertEqual(dec_inv["admission_state"], "paused")

    def test_later_stage_waits_count_once_per_interval_for_owning_request(self):
        busy = dict(stage("r", "ba", "work", 4), shared_locks=["go"], state="running", started_at=1, order=1)
        req_b = request("b", "s1, s2", 1)
        req_b["stages"] = ["s1", "s2"]
        batch_b = {"kind": "batch", "ticket": "bb", "state": "running", "phase": "execution",
                   "name": "verification batch", "members": ["b"], "queued_at": 1, "started_at": 1, "workers": 1}
        s1 = dict(stage("s1", "bb", "s1", 2), shared_locks=["go"], order=2)
        s2 = dict(stage("s2", "bb", "s2", 2), shared_locks=["go"], order=3)
        lines = trace(
            (2, {"r.resource": busy, "b.lease": req_b, "bb.lease": batch_b,
                 "s1.resource": s1, "s2.resource": s2}),
            (12, {"r.resource": None,
                  "s1.resource": dict(s1, state="running", started_at=12),
                  "s2.resource": dict(s2, state="running", started_at=12)}),
            (15, {"s1.resource": None, "s2.resource": None, "bb.lease": None, "b.lease": None}),
        )
        with patch("verification_resources.capacity"):
            projected = replay(lines)
        self.assertAlmostEqual(projected["b"]["phases"]["resource_wait"], 10.0, places=3)
        self.assertEqual(projected["b"]["first_blocker"]["kind"], "capacity")

    def test_compare_projects_against_older_checkout_without_read_trace_full(self):
        with tempfile.TemporaryDirectory() as tmp:
            old_checkout = Path(tmp) / "old-checkout"
            old_scripts = old_checkout / "scripts"
            (old_scripts / "verification_lifecycle").mkdir(parents=True)
            (old_scripts / "verification_lifecycle" / "__init__.py").write_text("", encoding="utf-8")
            # Older checkout has only read_trace (no read_trace_full) and no admission.py.
            (old_scripts / "verification_lifecycle" / "queue_trace.py").write_text(
                "def read_trace(lines):\n    raise AssertionError('must not call older checkout trace reader')\n",
                encoding="utf-8",
            )
            (old_scripts / "verification_resources.py").write_text(
                "def capacity():\n    return 4\n"
                "def order_of(e):\n    return e.get('order', 0)\n"
                "def allocated(candidate, records, limit):\n    return dict(candidate)\n"
                "def blocked_reason(candidate, records, now=None):\n    return None\n",
                encoding="utf-8",
            )
            (old_scripts / "verification_batch.py").write_text(
                "def batch_prefix(entries, operations):\n    return [e for e in entries if e.get('kind') == 'request'][:1]\n",
                encoding="utf-8",
            )
            trace_file = Path(tmp) / "trace.jsonl"
            work = dict(stage("s1", "b1", "work", 1), order=1)
            lines = trace(
                (1, {"r1.lease": request("r1", "work", 1),
                     "b1.lease": {"kind": "batch", "ticket": "b1", "state": "running", "phase": "execution",
                                  "name": "verification batch", "members": ["r1"], "queued_at": 1, "started_at": 1, "workers": 1},
                     "s1.resource": dict(work, state="running", started_at=1)}),
                (3, {"s1.resource": None, "b1.lease": None, "r1.lease": None}),
            )
            trace_file.write_text("\n".join(lines) + "\n", encoding="utf-8")
            rows = list(compare(trace_file, [old_checkout, ROOT]))
            self.assertEqual(len(rows), 1)
            self.assertEqual(rows[0]["ticket"], "r1")
            self.assertEqual(rows[0]["before"], 0)
            self.assertEqual(rows[0]["after"], 0)
