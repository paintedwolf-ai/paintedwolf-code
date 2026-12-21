"""Exercise queue recording and replay without accessing the machine's queue."""

import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from verification_lifecycle.queue_trace import observations, read_trace
from verification_replay import compare, prepare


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


class QueueReplayTests(unittest.TestCase):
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
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "sample"
            path.write_text("\n".join(lines))
            rows = list(compare(path, [ROOT, ROOT]))
        self.assertEqual([row["ticket"] for row in rows], ["a", "b", "c"])
        for key in ("observed", "before", "after"):
            self.assertEqual([row[key] is not None for row in rows], [True, True, False])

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

    def test_invalid_records_never_reach_scheduling(self):
        for lines in ([], ["{}"], ["{"], trace((1, {})), trace((2, {}), (1, {})),
                      trace((1, {}), (2, {"a.lease": None})),
                      trace((1, {}), (2, {"paused": 1})),
                      trace((1, {}), (2, {"a.lease": request("b", "a", 2)})),
                      trace((1, {}), (2, {"a.resource": stage("a", "a", "a", 0)}))):
            with self.subTest(lines=lines), self.assertRaises(ValueError):
                read_trace(lines)
