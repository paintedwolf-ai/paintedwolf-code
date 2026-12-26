"""Flexible coverage:changes admission (floor: 2), blocker diagnostics, and two-slot execution."""

import copy
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import verification_batch as batch
import verification_plan as plan
import verification_resources as resources
from verification_lifecycle.grants import allocated, minimum
from verification_tests.support import BatchFixture


# Minimal projected admission snapshots matching recorded incidents D, E, and G.
RECORDED_D = {
    "cap": 12,
    "now": 1797987400,
    "ops": [
        {
            "ticket": "01797987121385750900-d-cov",
            "order": 1797985701232859904,
            "batch": "batch-d-cov",
            "name": "coverage:changes",
            "locks": ["go"],
            "shared_locks": ["go"],
            "workers": 6,
            "estimate": 1337.479,
            "state": "queued",
        },
        {
            "ticket": "01797986722721753988-d-dig1",
            "order": 1797985705649831424,
            "batch": "batch-d-dig1",
            "name": "test:digest",
            "locks": ["go"],
            "shared_locks": ["go"],
            "workers": 4,
            "floor": 2,
            "estimate": None,
            "state": "running",
            "started_at": 1797986722.7238514,
        },
        {
            "ticket": "01797987085753349721-d-dig2",
            "order": 1797987005184281344,
            "batch": "batch-d-dig2",
            "name": "test:digest",
            "locks": ["go"],
            "shared_locks": ["go"],
            "workers": 6,
            "estimate": None,
            "state": "running",
            "started_at": 1797987085.7557008,
        },
    ],
}

RECORDED_E = {
    "cap": 12,
    "now": 1797987400,
    "runs": [
        {
            "name": "lint:full",
            "workers": 12,
            "state": "queued",
            "queued_at": 1797986205.824168,
            "kind": "request",
            "admissions": [{"locks": ["lint"], "shared_locks": [], "workers": 6, "estimate": 1267.526}],
            "admission": {"locks": ["lint"], "shared_locks": [], "workers": 6, "estimate": 1267.526},
            "compatibility": "compat-e-lint",
            "ticket": "00000000000000000008-e-lint",
        },
        {
            "name": "arch-lint:changes",
            "workers": 12,
            "state": "queued",
            "queued_at": 1797986209.484627,
            "kind": "request",
            "admissions": [{"locks": ["go"], "shared_locks": ["go"], "workers": 6, "estimate": 478.683, "floor": 2}],
            "admission": {"locks": ["go"], "shared_locks": ["go"], "workers": 6, "estimate": 478.683, "floor": 2},
            "compatibility": "compat-e-arch",
            "ticket": "00000000000000000009-e-arch",
        },
        {
            "name": "coverage:changes",
            "workers": 12,
            "state": "queued",
            "queued_at": 1797986213.121341,
            "kind": "request",
            "admissions": [{"locks": ["go"], "shared_locks": ["go"], "workers": 6, "estimate": 318.66}],
            "admission": {"locks": ["go"], "shared_locks": ["go"], "workers": 6, "estimate": 318.66},
            "compatibility": "compat-e-cov",
            "ticket": "00000000000000000010-e-cov",
        },
    ],
    "ops": [
        {
            "ticket": "01797987332840401754-e-run-cov",
            "order": 1797986198962025728,
            "batch": "batch-e-cov",
            "name": "coverage:changes",
            "locks": ["go"],
            "shared_locks": ["go"],
            "workers": 6,
            "estimate": 318.66,
            "state": "running",
            "started_at": 1797987332.8607228,
        },
        {
            "ticket": "01797987339824242626-e-run-budgets",
            "order": 1797986202340741888,
            "batch": "batch-e-budgets",
            "name": "budgets",
            "locks": ["go"],
            "shared_locks": ["go"],
            "workers": 1,
            "estimate": 140.207,
            "state": "running",
            "started_at": 1797987339.8491964,
        },
    ],
}

RECORDED_G = {
    "cap": 48,
    "now": 1797987400,
    "runs": [
        {
            "name": "external-exclusive",
            "workers": 48,
            "state": "queued",
            "queued_at": 1797986743.214327,
            "kind": "invocation",
            "ticket": "00000000000000000045-g-ext",
            "admission": {"locks": ["*"], "shared_locks": [], "workers": 48},
        },
        {
            "name": "build",
            "workers": 48,
            "state": "queued",
            "queued_at": 1797986781.0557177,
            "kind": "request",
            "admissions": [{"locks": [], "shared_locks": [], "workers": 24, "estimate": None}],
            "admission": {"locks": [], "shared_locks": [], "workers": 24, "estimate": None},
            "compatibility": "compat-g-build",
            "ticket": "00000000000000000046-g-build",
        },
    ],
    "ops": [
        {
            "ticket": "01797986957452934229-g-dig",
            "order": 1797986706168151040,
            "batch": "batch-g-dig",
            "name": "test:digest",
            "locks": ["go"],
            "shared_locks": ["go"],
            "workers": 5,
            "floor": 2,
            "estimate": None,
            "state": "running",
            "started_at": 1797986957.4538434,
        },
        {
            "ticket": "01797986743214993712-g-ext",
            "order": 1797986743214327040,
            "batch": "00000000000000000045-g-ext",
            "name": "external-exclusive",
            "locks": ["*"],
            "shared_locks": [],
            "workers": 48,
            "estimate": None,
            "state": "queued",
        },
    ],
}


class CoverageFloorAdmissionTests(unittest.TestCase):
    def test_catalog_declares_floor_two_and_rejects_invalid_floor_values(self):
        catalog = plan.catalog()
        cov = catalog["resources"]["coverage:changes"]
        self.assertEqual(cov, {
            "locks": ["go"],
            "shared_locks": ["go"],
            "workers": "shared",
            "floor": 2,
            "continuable": True,
            "build_caches": ["go"],
        })
        base = json.loads(plan.CATALOG.read_text())
        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / "verification-plan.json"

            def load(mutated):
                path.write_text(json.dumps(mutated))
                with patch.object(plan, "CATALOG", path):
                    return plan.catalog()

            for invalid in (0, -1, True, 2.0, "2", None):
                mutated = copy.deepcopy(base)
                mutated["resources"]["coverage:changes"]["floor"] = invalid
                with self.subTest(floor=invalid), self.assertRaises(ValueError):
                    load(mutated)

            for workers in ("all", 2):
                mutated = copy.deepcopy(base)
                mutated["resources"]["coverage:changes"]["workers"] = workers
                with self.subTest(workers=workers), self.assertRaises(ValueError):
                    load(mutated)

    def test_replay_recorded_d_e_g_fixtures(self):
        from verification_lifecycle.admission import choose_grant, memory_context

        def blocker_reason(candidate, records, now):
            _, blocker = choose_grant(candidate, records, mem_ctx=memory_context(dedicated=True), now=now)
            return blocker["reason"] if blocker is not None else None

        catalog = plan.catalog()
        stage = {"name": "coverage:changes", "kind": "task"}

        # Case D: 10 held admits coverage:changes at 2 with stale estimate cleared; 11 held waits.
        with patch.object(resources, "capacity", return_value=RECORDED_D["cap"]), \
                patch.object(resources, "dedicated_host", return_value=False):
            first, *others = copy.deepcopy(RECORDED_D["ops"])
            self.assertEqual(blocker_reason(dict(first), others, RECORDED_D["now"]), "worker capacity")
            profile = resources.stage_profile(None, stage, catalog, 12, {})
            self.assertEqual(profile["floor"], 2)
            flexible = {**first, "floor": profile["floor"]}
            granted = allocated(flexible, others, RECORDED_D["cap"])
            self.assertEqual(granted["workers"], 2)
            self.assertIsNone(granted["estimate"])
            self.assertIsNone(blocker_reason(granted, others, RECORDED_D["now"]))
            held11 = [{**others[0], "workers": 5}, others[1]]
            blocked = allocated(flexible, held11, RECORDED_D["cap"])
            self.assertEqual(blocked["workers"], 6)
            self.assertEqual(blocked["estimate"], first["estimate"])
            self.assertEqual(blocker_reason(blocked, held11, RECORDED_D["now"]), "worker capacity")

        # Case E: 7 held leaves 5 free; older 6-worker lint:full keeps priority and is named as blocker.
        plenty_mem = {"total_mib": 65536, "available_mib": 60000, "reserve_mib": 9831,
                      "budget_mib": 55705, "critical_pressure": False}
        with patch.object(resources, "capacity", return_value=RECORDED_E["cap"]), \
                patch.object(resources, "dedicated_host", return_value=False), \
                patch("verification_lifecycle.admission.host_memory_mib", return_value=plenty_mem):
            runs = copy.deepcopy(RECORDED_E["runs"])
            ops = copy.deepcopy(RECORDED_E["ops"])
            for run in runs:
                if run["name"] == "coverage:changes":
                    run["admission"]["floor"] = 2
                    run["admissions"][0]["floor"] = 2
            self.assertEqual(batch.batch_prefix(runs, ops), [])
            older = []
            reasons = {}
            for run in runs:
                reasons[run["name"]] = batch.admission_blocked(run, [*older, *ops])
                older.extend(batch.waiting_admissions(run))
            self.assertEqual(reasons["lint:full"], "worker capacity")
            self.assertTrue(reasons["arch-lint:changes"].startswith("earlier operation: lint:full (00000000000000000008-e-lint)"))
            self.assertTrue(reasons["coverage:changes"].startswith("earlier operation: lint:full (00000000000000000008-e-lint)"))

        # Case G: exclusive queued invocation remains blocked by the running Go digest, not capacity.
        with patch.object(resources, "capacity", return_value=RECORDED_G["cap"]), \
                patch.object(resources, "dedicated_host", return_value=False):
            self.assertEqual(batch.batch_prefix(RECORDED_G["runs"], RECORDED_G["ops"]), [])
            reason = blocker_reason(RECORDED_G["ops"][1], RECORDED_G["ops"][:1], RECORDED_G["now"])
            self.assertEqual(reason, "resource held by test:digest (01797986957452934229-g-dig)")

    def test_fixed_flags_explicit_one_worker_and_dedicated_host_stay_fixed(self):
        catalog = plan.catalog()
        cov = catalog["resources"]["coverage:changes"]
        stage = {"name": "coverage:changes", "kind": "task"}
        with patch.object(resources, "capacity", return_value=12), \
                patch.object(resources, "dedicated_host", return_value=False):
            for flags in (["-race"], ["-parallel=3"], ["-p=2"], ["-cpu=2"]):
                with self.subTest(flags=flags):
                    self.assertNotIn("floor", resources.bounded_profile(cov, {}, flags))
                    self.assertNotIn("floor", resources.stage_profile(None, stage, catalog, 12, {"GOFLAGS": " ".join(flags)}))
            explicit_one = {**cov, "workers": resources.demand(cov, 1)}
            self.assertEqual(explicit_one["workers"], 1)
            self.assertEqual(minimum(explicit_one), 1)
        with patch.object(resources, "capacity", return_value=12), \
                patch.object(resources, "dedicated_host", return_value=True):
            self.assertNotIn("floor", resources.bounded_profile(cov, {}, []))
            self.assertNotIn("floor", resources.stage_profile(None, stage, catalog, 12, {}))

    def test_capacity_sweep_never_exceeds_demand_or_capacity(self):
        """Derive every shared and fixed recipe from the real catalog and sweep capacities,
        caller budgets, free slots, and lock conflicts.

        Catalog floor propagation into queued requests and Reservations is reused from
        test_shared_grants_execution.py (`test_catalog_limits_propagate_from_queued_request_to_the_admitted_stage`),
        which loops over every catalog resource declaring `floor`.
        """
        from verification_lifecycle.admission import choose_grant, memory_context
        catalog = plan.catalog()["resources"]
        self.assertTrue(any("floor" in spec for spec in catalog.values()))
        self.assertTrue(any("floor" not in spec and spec["workers"] == "shared" for spec in catalog.values()))
        self.assertTrue(any(type(spec["workers"]) is int for spec in catalog.values()))
        for cap in (1, 2, 3, 4, 6, 8, 12, 36, 48):
            budgets = sorted({1, min(2, cap), max(1, cap // 2), cap})
            free_samples = sorted({0, 1, min(2, cap), max(1, cap // 2), cap})
            with patch.object(resources, "capacity", return_value=cap), \
                    patch.object(resources, "dedicated_host", return_value=False):
                for name, spec in catalog.items():
                    for requested in budgets:
                        nominal = resources.demand(spec, requested)
                        self.assertGreaterEqual(nominal, 1)
                        self.assertLessEqual(nominal, requested)
                        self.assertLessEqual(nominal, cap)
                        candidate = {**spec, "ticket": "cand", "name": name, "state": "queued",
                                     "workers": nominal, "estimate": 100.0, "order": 2}
                        for free in free_samples:
                            held = cap - free
                            compatible = ([{"ticket": "run", "name": "peer", "state": "running",
                                            "locks": ["__unrelated__"], "shared_locks": [],
                                            "workers": held, "order": 1}] if held else [])
                            chosen = allocated(candidate, compatible, cap)
                            _, blocker = choose_grant(
                                candidate, compatible, mem_ctx=memory_context(dedicated=True), now=100.0,
                            )
                            reason = blocker["reason"] if blocker is not None else None
                            with self.subTest(recipe=name, capacity=cap, requested=requested, free=free):
                                self.assertLessEqual(chosen["workers"], nominal)
                                self.assertLessEqual(chosen["workers"], cap)
                                if "floor" in spec:
                                    eff_floor = minimum(candidate)
                                    if free >= eff_floor:
                                        self.assertEqual(chosen["workers"], min(free, nominal))
                                        self.assertIsNone(reason)
                                        if chosen["workers"] < nominal:
                                            self.assertIsNone(chosen["estimate"])
                                    else:
                                        self.assertEqual(chosen["workers"], nominal)
                                        self.assertEqual(reason, "worker capacity")
                                else:
                                    self.assertEqual(chosen["workers"], nominal)
                                    expected = ("resource held by peer (run)" if held and "*" in spec["locks"]
                                                else (None if free >= nominal else "worker capacity"))
                                    self.assertEqual(reason, expected)
                            if held:
                                conflicting = [{"ticket": "run", "name": "holder", "state": "running",
                                                "locks": ["*"], "shared_locks": [],
                                                "workers": held, "order": 1}]
                                _, conflict_blocker = choose_grant(
                                    candidate, conflicting, mem_ctx=memory_context(dedicated=True), now=100.0,
                                )
                                conflict_reason = conflict_blocker["reason"] if conflict_blocker is not None else None
                                self.assertEqual(conflict_reason, "resource held by holder (run)")


class CoverageFloorBatchTests(BatchFixture):
    def _configure_coverage_fixture(self, *, fail_phase2=False):
        for key in ("GOFLAGS", "GO_TEST_P", "GO_TEST_PARALLEL", "GOMAXPROCS"):
            self.env.pop(key, None)
        self.env.update(PW_TEST_WORKERS="5", PW_TEST_CAPACITY="5", PW_TEST_HOST="shared")
        live = plan.catalog()
        self.catalog["resources"]["coverage:changes"] = live["resources"]["coverage:changes"]
        self.catalog["resources"]["busy"] = {"workers": 3, "locks": ["busy-lock"]}
        self.catalog["tasks"]["coverage:changes"] = ["coverage:changes"]
        self.catalog["tasks"]["busy"] = ["busy"]
        self.save_catalog()
        self.busy_started = self.root / "busy-started"
        self.p1_building = self.root / "p1-building"
        self.p1_built = self.root / "p1-built"
        self.p1_started = self.root / "p1-started"
        self.p1_tail = self.root / "p1-tail"
        self.p1_release = self.root / "p1-release"
        self.p2_started = self.root / "p2-started"
        self.p2_release = self.root / "p2-release"
        (self.repo / "task").write_text(f'''#!/usr/bin/env python3
import json, os, pathlib, sys, time
args = sys.argv[1:]
if "--dry" in args:
    sys.exit(0)
name = [a for a in (args[:args.index("--")] if "--" in args else args) if not a.startswith("-")][-1]
state = os.environ.get("PW_TEST_STAGE_CONTINUE_STATE")
cont = os.environ.get("PW_TEST_STAGE_CONTINUATION")
phase = 2 if state else 1
record = {{"name": name, "phase": phase, "workers": int(os.environ["PW_TEST_WORKERS"]),
           "go_test_p": int(os.environ["GO_TEST_P"]), "gomaxprocs": int(os.environ["GOMAXPROCS"])}}
with open(os.environ["FIXTURE_CALLS"], "a") as f:
    f.write(json.dumps(record) + "\\n")
if name == "busy":
    pathlib.Path({str(self.busy_started)!r}).touch()
    while not pathlib.Path(os.environ["FIXTURE_RELEASE"]).exists():
        time.sleep(0.01)
    sys.exit(0)
if name == "coverage:changes" and phase == 1:
    starts = pathlib.Path(os.environ["PW_TEST_NESTED_PACKAGE_STARTS"])
    raw = pathlib.Path(os.environ["PW_TEST_NESTED_STAGE_RAW"])
    with starts.open("a") as f:
        f.write(json.dumps({{"packages": ["fixture/a", "fixture/b"]}}) + "\\n")
        f.write(json.dumps({{"package": "fixture/a", "workers": 1}}) + "\\n")
    pathlib.Path({str(self.p1_building)!r}).touch()
    while not pathlib.Path({str(self.p1_built)!r}).exists():
        time.sleep(0.01)
    with starts.open("a") as f:
        f.write(json.dumps({{"package": "fixture/b", "workers": 1}}) + "\\n")
    pathlib.Path({str(self.p1_started)!r}).touch()
    while not pathlib.Path({str(self.p1_tail)!r}).exists():
        time.sleep(0.01)
    with raw.open("a") as f:
        f.write(json.dumps({{"Package": "fixture/a", "Action": "pass"}}) + "\\n")
    while not pathlib.Path({str(self.p1_release)!r}).exists():
        time.sleep(0.01)
    with raw.open("a") as f:
        f.write(json.dumps({{"Package": "fixture/b", "Action": "pass"}}) + "\\n")
    pathlib.Path(cont).write_text(json.dumps({{"own": ["fixture/a"], "blocks": {{"lycaon/a/a.go": [["1.1", "2.1", 1, True]]}}}}))
    sys.exit(0)
if name == "coverage:changes" and phase == 2:
    payload = json.loads(pathlib.Path(state).read_text())
    assert payload["own"] == ["fixture/a"]
    assert payload["blocks"]["lycaon/a/a.go"] == [["1.1", "2.1", 1, True]]
    pathlib.Path({str(self.p2_started)!r}).touch()
    while not pathlib.Path({str(self.p2_release)!r}).exists():
        time.sleep(0.01)
    sys.exit(1 if {fail_phase2!r} else 0)
sys.exit(0)
''')
        (self.repo / "task").chmod(0o755)
        self.git("add", "task", "scripts/verification-plan.json")
        self.git("-c", "user.name=Verification fixture", "-c", "user.email=fixture@example.invalid",
                 "commit", "-qm", "Coverage floor fixture")

    def test_two_slot_coverage_retains_during_build_releases_tail_and_reacquires_phase2(self):
        self._configure_coverage_fixture(fail_phase2=False)
        busy = self.start("busy")
        self.queued(1)
        self.queue.resume()
        self.await_condition(lambda: self.busy_started.exists(), busy)
        self.assertEqual(self.queue.status()["capacity"]["reserved"], 3)

        # With 3 held and 2 free, coverage:changes (floor: 2) starts phase 1 at 2 workers.
        cov = self.start("coverage:changes")
        self.await_condition(lambda: self.p1_building.exists(), cov)
        self.assertEqual(self.queue.status()["capacity"]["reserved"], 5)
        self.p1_built.touch()
        self.await_condition(lambda: self.p1_started.exists(), cov)
        self.assertEqual(self.queue.status()["capacity"]["reserved"], 5)
        p1_tickets = [op["ticket"] for op in self.queue.status().get("operations", [])
                      if op.get("name") == "coverage:changes" and op.get("state") == "running"]
        self.assertEqual(len(p1_tickets), 1)

        # Settling one of two started packages narrows the tail from 2 to 1.
        self.p1_tail.touch()
        self.await_condition(lambda: self.queue.status()["capacity"]["reserved"] == 4, cov)

        # Finishing phase 1 releases its reservation; with 3 held and 2 free,
        # phase 2 legitimately reacquires a fresh 2-worker grant beside busy.
        self.p1_release.touch()
        self.await_condition(lambda: self.p2_started.exists(), cov)
        self.assertEqual(self.queue.status()["capacity"]["reserved"], 5)
        p2_tickets = [op["ticket"] for op in self.queue.status().get("operations", [])
                      if op.get("name") == "coverage:changes" and op.get("state") == "running"]
        self.assertEqual(len(p2_tickets), 1)
        self.assertNotEqual(p2_tickets[0], p1_tickets[0])
        self.p2_release.touch()
        self.collect(cov)
        self.release.touch()
        self.collect(busy)

        cov_calls = [r for r in self.records() if r["name"] == "coverage:changes"]
        self.assertEqual([(r["phase"], r["workers"]) for r in cov_calls], [(1, 2), (2, 2)])
        for call in cov_calls:
            self.assertLessEqual(call["go_test_p"] * call["gomaxprocs"], call["workers"])
        receipts = {r["names"][0]: r for r in self.receipts()}
        cov_receipt = receipts["coverage:changes"]
        self.assertEqual(cov_receipt["status"], "passed")
        task_ev = cov_receipt["evidence"][0]["results"]["task"]
        self.assertEqual(len(task_ev["prior_logs"]), 1)
        self.assertTrue(Path(task_ev["prior_logs"][0]).exists())
        accounting, = cov_receipt["worker_releases"]
        self.assertEqual(accounting["workers"], 2)
        self.assertEqual([entry["workers"] for entry in accounting["released"]], [1])

    def test_two_slot_coverage_phase2_failure_preserves_logs(self):
        self._configure_coverage_fixture(fail_phase2=True)
        self.p1_built.touch()
        self.p1_tail.touch()
        self.p1_release.touch()
        self.p2_release.touch()
        busy = self.start("busy")
        self.queued(1)
        self.queue.resume()
        self.await_condition(lambda: self.busy_started.exists(), busy)
        cov = self.start("coverage:changes")
        self.await_condition(lambda: self.p1_started.exists(), cov)
        self.release.touch()
        self.collect(busy)
        self.collect(cov, 1)
        receipts = {r["names"][0]: r for r in self.receipts()}
        cov_receipt = receipts["coverage:changes"]
        self.assertEqual(cov_receipt["status"], "failed")
        task_ev = cov_receipt["evidence"][0]["results"]["task"]
        self.assertEqual(len(task_ev["prior_logs"]), 1)
        self.assertTrue(task_ev["log"].endswith("stage-003.log") or task_ev["log"].endswith("stage-002.log"))
        self.assertEqual(self.queue.status()["capacity"]["reserved"], 0)

    def test_two_slot_coverage_cancel_during_phase2_releases_without_pass(self):
        """Cancel deterministically once two-worker phase 2 is active with its gate closed.

        Between-phase cancellation remains covered in test_stage_continuation_execution.py.
        """
        self._configure_coverage_fixture(fail_phase2=False)
        self.p1_built.touch()
        self.p1_tail.touch()
        busy = self.start("busy")
        self.queued(1)
        self.queue.resume()
        self.await_condition(lambda: self.busy_started.exists(), busy)
        cov = self.start("coverage:changes")
        self.await_condition(lambda: self.p1_started.exists(), cov)
        self.p1_release.touch()
        self.await_condition(lambda: self.p2_started.exists(), cov)
        self.assertEqual(self.queue.status()["capacity"]["reserved"], 5)
        cov.terminate()
        self.collect(cov, 130)
        self.release.touch()
        self.collect(busy)
        self.await_condition(lambda: self.queue.status()["capacity"]["reserved"] == 0)
        receipts = {r["names"][0]: r for r in self.receipts()}
        self.assertIn(receipts["coverage:changes"]["status"], {"cancelled", "unverified"})


if __name__ == "__main__":
    unittest.main()
