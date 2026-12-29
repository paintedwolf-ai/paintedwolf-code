"""Verify combined CPU and memory admission across execution, status, replay, and crash recovery."""

import importlib.util
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

import verification_batch as batch
import verification_history as history
import verification_resources as resources
from verification_lifecycle.admission import (
    check_schedulable,
    decide_operation,
    host_snapshot,
)
from verification_lifecycle.memory import (
    LINT_FULL_INITIAL_MIB,
    MEMORY_PER_WORKER_MIB,
    MIB_PER_GIB,
    SEED_MEMORY_FLOORS_MIB,
    memory_budget_mib,
    operation_memory_charge,
    system_reserve_mib,
)
from verification_lifecycle.queue_replay import replay

SCRIPTS = Path(__file__).resolve().parents[2]
_SPEC = importlib.util.spec_from_file_location("test_execution_memory", SCRIPTS / "test-execution.py")
execution = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(execution)


def _mem(total_gib, available_gib=None, *, critical=False, rss=None):
    total_mib = int(total_gib * MIB_PER_GIB) if total_gib is not None else None
    avail_mib = int(available_gib * MIB_PER_GIB) if available_gib is not None else None
    info = {
        "total_mib": total_mib,
        "available_mib": avail_mib,
        "reserve_mib": system_reserve_mib(total_mib),
        "budget_mib": memory_budget_mib(total_mib),
        "critical_pressure": critical,
    }
    if rss is not None:
        info["operation_rss_mib"] = rss
    return info


class MemoryAdmissionTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="memory-admission-")
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.queue = execution.Queue(self.root / "queue", self.root / "history")

    def test_system_reserve_budget_and_seed_floors(self):
        # 30 GiB host: reserve max(2 GiB, ceil(15%)) = 4608 MiB (4.5 GiB), budget = 26112 MiB (25.5 GiB).
        self.assertEqual(system_reserve_mib(30 * MIB_PER_GIB), 4608)
        self.assertEqual(memory_budget_mib(30 * MIB_PER_GIB), 26112)
        # Tiny 8 GiB host: reserve max(2 GiB, ceil(15%)) = 2048 MiB (2 GiB), budget = 6144 MiB (6 GiB).
        self.assertEqual(system_reserve_mib(8 * MIB_PER_GIB), 2048)
        self.assertEqual(memory_budget_mib(8 * MIB_PER_GIB), 6144)
        # Seed floors match unified memory constants.
        self.assertEqual(SEED_MEMORY_FLOORS_MIB["arch-lint:changes"], 7 * MIB_PER_GIB)
        self.assertEqual(SEED_MEMORY_FLOORS_MIB["arch-lint:report"], 7 * MIB_PER_GIB)
        self.assertEqual(SEED_MEMORY_FLOORS_MIB["lint:full"], LINT_FULL_INITIAL_MIB)
        self.assertEqual(SEED_MEMORY_FLOORS_MIB["lint:full"], 11 * MIB_PER_GIB)
        self.assertEqual(MEMORY_PER_WORKER_MIB, 2 * MIB_PER_GIB)

        # Charge is max(2 GiB * workers, floor) and records source.
        charge, src = operation_memory_charge({"name": "arch-lint:changes", "workers": 3}, 3)
        self.assertEqual((charge, src), (7 * MIB_PER_GIB, "seed_floor"))
        charge, src = operation_memory_charge({"name": "lint:full", "workers": 6}, 6)
        self.assertEqual((charge, src), (12 * MIB_PER_GIB, "worker_default"))
        charge, src = operation_memory_charge({"name": "lint:full", "workers": 2}, 2)
        self.assertEqual((charge, src), (11 * MIB_PER_GIB, "seed_floor"))
        charge, src = operation_memory_charge({"name": "test:digest", "workers": 3}, 3)
        self.assertEqual((charge, src), (6 * MIB_PER_GIB, "worker_default"))

    def test_30gib_host_blocks_third_stage_in_both_request_orders_and_resumes_on_release(self):
        # 26 GiB host (budget 22.1 GiB): arch-lint (7 GiB), lint:full (12 GiB at 6w), fixed stage (6 GiB at 3w).
        # Order A: arch-lint + lint:full running (19 GiB), then fixed 6 GiB stage waits until one finishes.
        mem_26 = _mem(26, 24, rss={})
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}), \
                patch("verification_lifecycle.admission.host_memory_mib", return_value=mem_26):
            with resources.Reservation(self.queue, execution.lock_file, "b1", "arch-lint:changes",
                                       {"locks": ["go"], "shared_locks": ["go"], "workers": 3}, 12, order=1) as arch, \
                    resources.Reservation(self.queue, execution.lock_file, "b2", "lint:full",
                                          {"locks": ["lint"], "shared_locks": [], "workers": 6}, 12, order=2) as full, \
                    resources.Reservation(self.queue, execution.lock_file, "b3", "test:digest",
                                          {"locks": ["go"], "shared_locks": ["go"], "workers": 3}, 12, order=3) as fixed:
                self.assertTrue(arch.try_acquire())
                self.assertEqual(arch.entry["memory_mib"], 7 * MIB_PER_GIB)
                self.assertEqual(arch.entry["memory_source"], "seed_floor")
                mem_26["operation_rss_mib"] = {arch.entry["ticket"]: 4096}
                self.assertTrue(full.try_acquire())
                self.assertEqual(full.entry["memory_mib"], 12 * MIB_PER_GIB)
                # Lint memory is included when admitting a different kind of work (go stage).
                mem_26["operation_rss_mib"][full.entry["ticket"]] = 4096
                self.assertFalse(fixed.try_acquire())
                status = batch.status_details(self.queue)
                fixed_op = next(op for op in status["operations"] if op["ticket"] == fixed.entry["ticket"])
                self.assertEqual(fixed_op["admission_state"], "blocked")
                self.assertEqual(fixed_op["first_blocker"]["kind"], "memory")
                self.assertEqual(fixed_op["first_blocker"]["memory_reason"], "budget")
                # Release lint:full -> fixed stage now fits and starts.
                full.__exit__(None, None, None)
                mem_26["operation_rss_mib"].pop(full.entry["ticket"], None)
                self.assertTrue(fixed.try_acquire())
                self.assertEqual(fixed.entry["memory_mib"], 6 * MIB_PER_GIB)

        # Order B: fixed 6 GiB + arch-lint 7 GiB running (13 GiB), then lint:full (12 GiB) waits until release.
        mem_26_b = _mem(26, 24, rss={})
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}), \
                patch("verification_lifecycle.admission.host_memory_mib", return_value=mem_26_b):
            with resources.Reservation(self.queue, execution.lock_file, "b1", "test:digest",
                                       {"locks": ["go"], "shared_locks": ["go"], "workers": 3}, 12, order=1) as fixed, \
                    resources.Reservation(self.queue, execution.lock_file, "b2", "arch-lint:changes",
                                          {"locks": ["go"], "shared_locks": ["go"], "workers": 3}, 12, order=2) as arch, \
                    resources.Reservation(self.queue, execution.lock_file, "b3", "lint:full",
                                          {"locks": ["lint"], "shared_locks": [], "workers": 6}, 12, order=3) as full:
                self.assertTrue(fixed.try_acquire())
                mem_26_b["operation_rss_mib"] = {fixed.entry["ticket"]: 2048}
                self.assertTrue(arch.try_acquire())
                mem_26_b["operation_rss_mib"][arch.entry["ticket"]] = 4096
                self.assertFalse(full.try_acquire())
                # Release arch-lint -> lint:full now starts cleanly.
                arch.__exit__(None, None, None)
                mem_26_b["operation_rss_mib"].pop(arch.entry["ticket"], None)
                self.assertTrue(full.try_acquire())

    def test_flexible_stage_chooses_largest_width_fitting_memory_and_prevents_starvation(self):
        # 24 GiB host -> reserve 3687 MiB, budget 20889 MiB (~20.4 GiB).
        # Running arch-lint uses 12288 MiB, leaving 8601 MiB -> fits width 4 (8192 MiB), not 5 (10240 MiB).
        running = [{"ticket": "r1", "name": "arch-lint:changes", "state": "running", "workers": 3,
                    "locks": ["go"], "shared_locks": ["go"], "memory_mib": 12288, "order": 1,
                    "started_at": 100.0, "estimate": 30.0}]
        flex = {"ticket": "q1", "name": "test:digest", "state": "queued", "workers": 6, "floor": 2,
                "locks": ["go"], "shared_locks": ["go"], "order": 2}
        mem_24 = _mem(24, 22, rss={"r1": 4096})
        decision = decide_operation(flex, running, capacity_limit=12, memory=mem_24, dedicated=False, now=100.0)
        self.assertEqual(decision["admission_state"], "admissible")
        self.assertEqual(decision["planned_grant"], 4)
        self.assertEqual(decision["planned_memory_mib"], 8192)
        self.assertEqual(decision["memory_source"], "worker_default")

        # Fairness: earlier queued 12 GiB waiter cannot be delayed by a younger 6 GiB stage without short estimate.
        older = {"ticket": "q-old", "name": "lint:full", "state": "queued", "workers": 6,
                 "locks": ["lint"], "shared_locks": [], "order": 2}
        younger = {"ticket": "q-new", "name": "test:digest", "state": "queued", "workers": 3,
                   "locks": ["go"], "shared_locks": ["go"], "order": 3}
        blocked = decide_operation(younger, [*running, older, younger], capacity_limit=12,
                                   memory=mem_24, dedicated=False, now=100.0)
        self.assertEqual(blocked["admission_state"], "blocked")
        self.assertEqual(blocked["first_blocker"]["kind"], "earlier_operation")
        self.assertEqual(blocked["first_blocker"]["blocking_ticket"], "q-old")
        # Younger stage with an estimate finishing before shadow_start (130.0) may backfill.
        backfill = {**younger, "estimate": 10.0}
        allowed = decide_operation(backfill, [*running, older, backfill], capacity_limit=12,
                                   memory=mem_24, dedicated=False, now=100.0)
        self.assertEqual(allowed["admission_state"], "admissible")
        # Once running arch-lint finishes, older waiter starts immediately (no starvation).
        cleared = decide_operation(older, [older, younger], capacity_limit=12,
                                   memory=_mem(24, 22, rss={}), dedicated=False, now=131.0)
        self.assertEqual(cleared["admission_state"], "admissible")

    def test_external_memory_pressure_attributable_rss_and_missing_counters(self):
        # External memory use on 30 GiB host (reserve 4.5 GiB): 10 GiB available blocks 11 GiB lint:full
        # temporarily (NOT permanently unschedulable), and allows it once pressure clears.
        cand = {"ticket": "q1", "name": "lint:full", "state": "queued", "workers": 5,
                "locks": ["lint"], "shared_locks": [], "order": 1}
        low_avail = decide_operation(cand, [], capacity_limit=12,
                                     memory=_mem(30, 10, rss={}), dedicated=False)
        self.assertEqual(low_avail["admission_state"], "blocked")
        self.assertEqual(low_avail["first_blocker"]["kind"], "memory")
        self.assertEqual(low_avail["first_blocker"]["memory_reason"], "available_memory")
        self.assertIsNone(check_schedulable(cand, capacity_limit=12,
                                            memory=_mem(30, 10, critical=True), dedicated=False))
        recovered = decide_operation(cand, [], capacity_limit=12,
                                     memory=_mem(30, 16, rss={}), dedicated=False)
        self.assertEqual(recovered["admission_state"], "admissible")

        # Attributable RSS subtracts only the unused portion of existing charges.
        running = [{"ticket": "r1", "name": "arch-lint:changes", "state": "running", "workers": 3,
                    "locks": ["go"], "shared_locks": ["go"], "memory_mib": 12288, "order": 1}]
        # r1 uses 4 GiB RSS -> 8 GiB unconsumed. With 18 GiB available, 18 - 8 - 10 = 0 < 4.5 GiB -> blocked.
        tight = decide_operation(cand, running, capacity_limit=12,
                                 memory=_mem(30, 18, rss={"r1": 4096}), dedicated=False)
        self.assertEqual(tight["admission_state"], "blocked")
        self.assertEqual(tight["first_blocker"]["memory_reason"], "available_memory")
        self.assertEqual(tight["first_blocker"]["unconsumed_memory_mib"], 8192)
        # With 24 GiB available, 24 - 8 - 10 = 6 >= 4.5 GiB -> admitted!
        safe = decide_operation(cand, running, capacity_limit=12,
                                memory=_mem(30, 24, rss={"r1": 4096}), dedicated=False)
        self.assertEqual(safe["admission_state"], "admissible")

        # Unavailable attribution: uses static ledger and stops new starts on OS critical pressure.
        no_attr_ok = decide_operation(cand, running, capacity_limit=12,
                                      memory={"total_mib": 30720, "available_mib": 10240,
                                              "critical_pressure": False, "operation_rss_mib": None},
                                      dedicated=False)
        self.assertEqual(no_attr_ok["admission_state"], "admissible")
        no_attr_crit = decide_operation(cand, running, capacity_limit=12,
                                        memory={"total_mib": 30720, "available_mib": 10240,
                                                "critical_pressure": True, "operation_rss_mib": None},
                                        dedicated=False)
        self.assertEqual(no_attr_crit["admission_state"], "blocked")
        self.assertEqual(no_attr_crit["first_blocker"]["memory_reason"], "os_critical_pressure")

        # Missing counters fall back cleanly without crashing or falsely marking unschedulable.
        missing = decide_operation(cand, [], capacity_limit=12,
                                   memory={"total_mib": None, "available_mib": None,
                                           "critical_pressure": False, "operation_rss_mib": None},
                                   dedicated=False)
        self.assertEqual(missing["admission_state"], "admissible")

    def test_observed_peak_history_requires_five_clean_samples_and_uses_p95_times_125(self):
        total_32 = 32 * MIB_PER_GIB
        # Partial/invalid observations are ignored.
        for bad in (None, 0, -100, float("nan"), float("inf")):
            history.record_memory_peak(self.queue, "lint:full", "linux", 4, bad, total_mib=total_32)
        self.assertEqual(history.read_memory_peaks(self.queue), {})

        # 4 samples are not enough to override seed floor.
        for val in (10000, 11000, 12000, 13000):
            history.record_memory_peak(self.queue, "lint:full", "linux", 4, val, total_mib=total_32)
        peaks = history.read_memory_peaks(self.queue)
        charge, src = operation_memory_charge({"name": "lint:full", "workers": 4}, 4,
                                              memory_history=peaks, platform_name="linux", total_mib=total_32)
        self.assertEqual((charge, src), (LINT_FULL_INITIAL_MIB, "seed_floor"))

        # 5th sample activates ceil(1.25 * nearest-rank p95) = ceil(1.25 * 14000) = 17500.
        history.record_memory_peak(self.queue, "lint:full", "linux", 4, 14000, total_mib=total_32)
        peaks = history.read_memory_peaks(self.queue)
        charge, src = operation_memory_charge({"name": "lint:full", "workers": 4}, 4,
                                              memory_history=peaks, platform_name="linux", total_mib=total_32)
        self.assertEqual((charge, src), (17500, "observed_peak"))

        # Reading history without total_mib never probes host_memory_mib().
        with patch("verification_lifecycle.memory.host_memory_mib", side_effect=AssertionError("must not probe")):
            self.assertEqual(history.memory_peak_samples(peaks, "lint:full", "linux", 4), [])

        # Different width or platform does not reuse width-4 linux peaks.
        charge_w2, src_w2 = operation_memory_charge({"name": "lint:full", "workers": 2}, 2,
                                                    memory_history=peaks, platform_name="linux", total_mib=total_32)
        self.assertEqual((charge_w2, src_w2), (LINT_FULL_INITIAL_MIB, "seed_floor"))
        charge_mac, src_mac = operation_memory_charge({"name": "lint:full", "workers": 4}, 4,
                                                      memory_history=peaks, platform_name="darwin", total_mib=total_32)
        self.assertEqual((charge_mac, src_mac), (LINT_FULL_INITIAL_MIB, "seed_floor"))

        # Seed floor remains lower bound even when observed peaks are smaller.
        for _ in range(6):
            history.record_memory_peak(self.queue, "arch-lint:changes", "linux", 3, 2000, total_mib=total_32)
        peaks = history.read_memory_peaks(self.queue)
        charge_arch, src_arch = operation_memory_charge({"name": "arch-lint:changes", "workers": 3}, 3,
                                                        memory_history=peaks, platform_name="linux", total_mib=total_32)
        self.assertEqual((charge_arch, src_arch), (7 * MIB_PER_GIB, "seed_floor"))

    def test_tiny_host_rejects_unschedulable_before_enqueue_and_terminates_existing_requests(self):
        # 8 GiB tiny host: budget = 6 GiB. arch-lint (7 GiB) cannot fit even alone.
        mem_8 = _mem(8, 7, rss={})
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "4", "PW_TEST_HOST": "shared"}), \
                patch("verification_lifecycle.admission.host_memory_mib", return_value=mem_8):
            # 1. Pre-enqueue rejection in subscribe() leaves no lease file behind.
            plan = {"names": ["arch-lint:changes"],
                    "stages": [{"kind": "task", "name": "arch-lint:changes", "arguments": ["arch-lint:changes"]}]}
            env = {"PW_TEST_WORKERS": "4"}
            code = batch.subscribe(self.queue, execution.Lease, execution.lock_file,
                                   self.root, Path(sys.executable), ["arch-lint:changes"], plan, env)
            self.assertEqual(code, 2)
            self.assertEqual(list(self.queue.root.glob("*.lease")), [])

            # 2. Existing reservation terminates with UnschedulableError instead of waiting forever.
            with resources.Reservation(self.queue, execution.lock_file, "b1", "arch-lint:changes",
                                       {"locks": ["go"], "shared_locks": ["go"], "workers": 2}, 4) as res:
                with self.assertRaises(resources.UnschedulableError) as ctx:
                    res.acquire(lambda: True)
                self.assertEqual(ctx.exception.blocker["kind"], "unschedulable")
                self.assertTrue(ctx.exception.blocker["permanent"])
                self.assertEqual(ctx.exception.blocker["required_memory_mib"], 7 * MIB_PER_GIB)

            # 3. Existing standalone Lease.acquire terminates with UnschedulableError.
            with execution.Lease(self.queue, "lint:full", 4, {"kind": "invocation"}) as lease, \
                    resources.Reservation(self.queue, execution.lock_file, lease.entry["ticket"], "lint:full",
                                          {"locks": ["lint"], "shared_locks": [], "workers": 2}, 4) as res:
                with self.assertRaises(resources.UnschedulableError):
                    lease.acquire(res)

            # 4. Dedicated CI host is unchanged even on an 8 GiB host.
            with patch.dict(os.environ, {"PW_TEST_HOST": "dedicated"}):
                with resources.Reservation(self.queue, execution.lock_file, "b-ci", "arch-lint:changes",
                                           {"locks": ["go"], "shared_locks": ["go"], "workers": 2}, 4) as ci_res:
                    self.assertTrue(ci_res.try_acquire())

    def test_inherited_grant_and_mixed_version_coexistence_and_crash_flock_release(self):
        mem_24 = _mem(24, 22, rss={})
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}), \
                patch("verification_lifecycle.admission.host_memory_mib", return_value=mem_24):
            # 1. Live grant carries memory_mib and memory_source through inherited_resources.
            with resources.Reservation(self.queue, execution.lock_file, "b-parent", "arch-lint:changes",
                                       {"locks": ["go"], "shared_locks": ["go"], "workers": 3}, 12) as parent_res:
                self.assertTrue(parent_res.try_acquire())
                parent = {"ticket": "b-parent"}
                with patch.dict(os.environ, PW_TEST_RESOURCE_FD=str(parent_res.file.fileno())):
                    inherited = self.queue.inherited_admission(parent)
                self.assertEqual(inherited["workers"], 3)
                self.assertEqual(inherited["memory_mib"], 7 * MIB_PER_GIB)
                self.assertEqual(inherited["memory_source"], "seed_floor")

            # 2. Legacy running reservation (missing memory_mib & scheduler_revision) is charged conservatively,
            #    while unclassifiable legacy work blocks overlap.
            legacy_ok = {"ticket": "leg-1", "name": "lint:full", "state": "running", "workers": 4,
                         "locks": ["lint"], "shared_locks": [], "order": 1}
            cand = {"ticket": "new-1", "name": "arch-lint:changes", "state": "queued", "workers": 3,
                    "locks": ["go"], "shared_locks": ["go"], "order": 2}
            # legacy lint:full (11 GiB seed) + arch-lint (7 GiB) = 18 GiB > 17 GiB budget on 20 GiB host.
            dec_legacy = decide_operation(cand, [legacy_ok, cand], capacity_limit=12,
                                          memory=_mem(20, 18, rss={"leg-1": 2048}), dedicated=False)
            self.assertEqual(dec_legacy["admission_state"], "blocked")
            self.assertEqual(dec_legacy["first_blocker"]["memory_reason"], "budget")

            legacy_bad = {"ticket": "leg-bad", "name": "", "state": "running", "workers": 2,
                          "locks": ["go"], "shared_locks": ["go"], "order": 1}
            dec_unclass = decide_operation(cand, [legacy_bad, cand], capacity_limit=12,
                                           memory=_mem(64, 60, rss={"leg-bad": 1024}), dedicated=False)
            self.assertEqual(dec_unclass["admission_state"], "blocked")
            self.assertEqual(dec_unclass["first_blocker"]["memory_reason"], "legacy_unclassifiable")

            # 3. Real subprocess holding a flock'd 12 GiB reservation gets SIGKILL'd -> OS releases flock ->
            #    CPU, memory, and locks return immediately and waiting work acquires cleanly.
            holder_code = (
                "import fcntl, json, sys, time\n"
                "path = sys.argv[1]\n"
                "f = open(path, 'x+')\n"
                "fcntl.flock(f, fcntl.LOCK_EX)\n"
                "f.write(json.dumps({'ticket': '00000000000000000001-crash', 'order': 1, 'batch': 'b-crash', "
                "'name': 'arch-lint:changes', 'locks': ['go'], 'shared_locks': ['go'], 'workers': 3, "
                "'memory_mib': 12288, 'memory_source': 'seed_floor', 'state': 'running', 'started_at': time.time()}))\n"
                "f.flush()\n"
                "print('READY', flush=True)\n"
                "time.sleep(60)\n"
            )
            res_path = self.queue.root / "00000000000000000001-crash.resource"
            proc = subprocess.Popen([sys.executable, "-c", holder_code, str(res_path)],
                                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            try:
                self.assertEqual(proc.stdout.readline().strip(), "READY")
                mem_24["operation_rss_mib"] = {"00000000000000000001-crash": 1024}
                with resources.Reservation(self.queue, execution.lock_file, "b-wait", "lint:full",
                                           {"locks": ["lint"], "shared_locks": [], "workers": 6}, 12, order=2) as waiter:
                    # 12 GiB + 12 GiB = 24 GiB > 20.4 GiB budget -> blocked while holder is alive.
                    self.assertFalse(waiter.try_acquire())
                    os.kill(proc.pid, signal.SIGKILL)
                    proc.wait()
                    mem_24["operation_rss_mib"] = {}
                    # OS released the flock; entries() reclaims the dead file and waiter acquires immediately.
                    self.assertTrue(waiter.try_acquire())
                    self.assertFalse(res_path.exists())
            finally:
                if proc.poll() is None:
                    proc.kill()
                    proc.wait()

    def test_replay_enforces_recorded_memory_limit_and_pressure(self):
        # 30 GiB host trace: arch-lint (12 GiB) + lint:full (12 GiB) running; 6 GiB stage waits until lint:full ends.
        lines = [
            json.dumps({"version": 1, "capacity": 12, "batch_limit": 8, "memory_total_mib": 30720}),
            json.dumps({"at": 1.0, "monotonic_delta": 0.0, "changes": {
                "a.resource": {"ticket": "a", "batch": "ba", "name": "arch-lint:changes", "state": "running",
                               "workers": 3, "locks": ["go"], "shared_locks": ["go"], "order": 1,
                               "started_at": 0.5, "memory_mib": 12288, "memory_source": "seed_floor"},
                "b.resource": {"ticket": "b", "batch": "bb", "name": "lint:full", "state": "running",
                               "workers": 6, "locks": ["lint"], "shared_locks": [], "order": 2,
                               "started_at": 0.5, "memory_mib": 12288, "memory_source": "worker_default"},
                "c-inv.lease": {"kind": "invocation", "ticket": "c-inv", "name": "test:digest",
                                "state": "queued", "workers": 3, "queued_at": 1.0},
                "c.resource": {"ticket": "c", "batch": "c-inv", "name": "test:digest", "state": "queued",
                               "workers": 3, "locks": ["go"], "shared_locks": ["go"], "order": 3,
                               "memory_mib": 6144, "memory_source": "worker_default"},
            }}),
            json.dumps({"at": 5.0, "monotonic_delta": 4.0, "changes": {"b.resource": None}}),
            json.dumps({"at": 5.0, "monotonic_delta": 4.0, "changes": {
                "c.resource": {"ticket": "c", "batch": "c-inv", "name": "test:digest", "state": "running",
                               "workers": 3, "locks": ["go"], "shared_locks": ["go"], "order": 3,
                               "started_at": 5.0, "memory_mib": 6144, "memory_source": "worker_default"},
            }}),
            json.dumps({"at": 8.0, "monotonic_delta": 7.0, "changes": {
                "a.resource": None, "c.resource": None, "c-inv.lease": None,
            }}),
        ]
        # Replay enforces recorded shared-host memory even when running under PW_TEST_HOST=dedicated.
        with patch.dict(os.environ, {"PW_TEST_HOST": "dedicated"}), patch("verification_resources.capacity"):
            projected = replay(lines)
            op_c = {"ticket": "c", "batch": "bc", "name": "test:digest", "state": "queued",
                    "workers": 3, "locks": ["go"], "shared_locks": ["go"], "order": 3}
            dec_c = decide_operation(op_c, [
                {"ticket": "a", "batch": "ba", "name": "arch-lint:changes", "state": "running",
                 "workers": 3, "locks": ["go"], "shared_locks": ["go"], "order": 1, "memory_mib": 12288},
                {"ticket": "b", "batch": "bb", "name": "lint:full", "state": "running",
                 "workers": 6, "locks": ["lint"], "shared_locks": [], "order": 2, "memory_mib": 12288},
                op_c,
            ], capacity_limit=12, memory=_mem(30, 28, rss={"a": 4096, "b": 4096}), dedicated=False, now=10.0)
        self.assertEqual(projected["c-inv"]["wait"], 4.0)
        self.assertEqual(projected["c-inv"]["first_blocker"]["kind"], "memory")
        self.assertEqual(projected["c-inv"]["first_blocker"]["memory_reason"], "budget")
        self.assertEqual(projected["c-inv"]["phases"]["resource_wait"], 4.0)
        self.assertEqual(dec_c["admission_state"], "blocked")
        self.assertEqual(dec_c["first_blocker"]["kind"], "memory")
        self.assertNotIn("_mem_ctx", host_snapshot([], [], capacity_limit=12, memory=_mem(30, 28), now=10.0))

    def test_lint_scope_analysis_width_reads_memory_constants_from_single_source(self):
        import ast
        lint_scope_path = SCRIPTS / "ci_policy" / "lint_scope.py"
        tree = ast.parse(lint_scope_path.read_text(encoding="utf-8"), filename=str(lint_scope_path))
        imported = {
            alias.name
            for node in ast.walk(tree)
            if isinstance(node, ast.ImportFrom) and node.module == "verification_lifecycle.memory"
            for alias in node.names
        }
        self.assertTrue(
            {"MEMORY_PER_WORKER_MIB", "LINT_FULL_INITIAL_MIB", "LINT_FULL_WORKER_STEP_MIB"}.issubset(imported)
        )
        fn = next(n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name == "analysis_width")
        literals = {
            n.value for n in ast.walk(fn)
            if isinstance(n, ast.Constant) and type(n.value) is int and n.value > 1
        }
        self.assertEqual(literals, set(), f"unexpected numeric memory literals in analysis_width: {literals}")

    def test_observed_peak_near_or_above_budget_runs_alone_and_protects_reserve(self):
        # 16 GiB host: reserve = ceil(15% of 16384) = 2458 MiB, budget = 13926 MiB.
        # Realistic idle host has 1.5 GiB used by OS -> 14.5 GiB (14848 MiB) available.
        # Fixed floor for lint:full is 11264 MiB (14848 - 11264 = 3584 >= 2458).
        # Both a near-budget observed peak (10963 -> 13704 <= 13926) and an above-budget
        # observed peak (12000 -> 15000 capped at 13926) must start alone and block peers.
        budget_16 = memory_budget_mib(16 * MIB_PER_GIB)
        self.assertEqual(budget_16, 13926)
        lint_spec = {"locks": ["lint"], "shared_locks": [], "workers": 4}
        peer_spec = {"locks": ["go"], "shared_locks": ["go"], "workers": 1}

        for label, peak_mib, expected_charge in (
            ("near_budget_10963", 10963, 13704),
            ("above_budget_12000", 12000, budget_16),
        ):
            with self.subTest(case=label):
                case_queue = execution.Queue(self.root / f"q-{label}", self.root / f"h-{label}")
                for _ in range(5):
                    history.record_memory_peak(case_queue, "lint:full", sys.platform, 4, peak_mib,
                                               total_mib=16 * MIB_PER_GIB)
                mem_16 = _mem(16, 14.5, rss={})
                with patch.dict(os.environ, {"PW_TEST_CAPACITY": "8", "PW_TEST_HOST": "shared"}), \
                        patch("verification_lifecycle.admission.host_memory_mib", return_value=mem_16):
                    self.assertIsNone(check_schedulable(
                        {"name": "lint:full", **lint_spec}, capacity_limit=8, memory=mem_16, dedicated=False,
                    ))
                    with resources.Reservation(case_queue, execution.lock_file, "b1", "lint:full",
                                               lint_spec, 8, order=1) as sixth, \
                            resources.Reservation(case_queue, execution.lock_file, "b2", "test:digest",
                                                  peer_spec, 8, order=2) as peer:
                        self.assertTrue(sixth.try_acquire())
                        self.assertEqual(sixth.entry["memory_mib"], expected_charge)
                        self.assertEqual(sixth.entry["memory_source"], "observed_peak")
                        mem_16["operation_rss_mib"] = {sixth.entry["ticket"]: 2048}
                        # Second job cannot start concurrently while the near/full-budget job runs.
                        self.assertFalse(peer.try_acquire())
                        # Once the sixth run finishes, the waiting peer starts cleanly.
                        sixth.__exit__(None, None, None)
                        mem_16["operation_rss_mib"] = {}
                        self.assertTrue(peer.try_acquire())

        # On a 16 GiB host with 12.5 GiB (12800 MiB) free (non-queue usage 3.5 GiB > reserve 2.4 GiB,
        # yet still >= 11264 MiB floor), lint:full starts when alone without double-counting the reserve.
        tight_peaks = history.read_memory_peaks(
            execution.Queue(self.root / "q-near_budget_10963", self.root / "h-near_budget_10963")
        )
        enough_solo = decide_operation(
            {"ticket": "q1", "name": "lint:full", "state": "queued", "order": 1, **lint_spec},
            [], capacity_limit=8, memory=_mem(16, 12.5, rss={}), memory_history=tight_peaks, dedicated=False,
        )
        self.assertEqual(enough_solo["admission_state"], "admissible")

        # When external programs leave less free than the stage needs (10 GiB = 10240 MiB < 11264 MiB),
        # the solo operation waits and states both how much is free and how much it needs.
        low_solo = decide_operation(
            {"ticket": "q1", "name": "lint:full", "state": "queued", "order": 1, **lint_spec},
            [], capacity_limit=8, memory=_mem(16, 10, rss={}), dedicated=False,
        )
        self.assertEqual(low_solo["admission_state"], "blocked")
        self.assertEqual(low_solo["first_blocker"]["kind"], "memory")
        self.assertEqual(low_solo["first_blocker"]["memory_reason"], "available_memory")
        self.assertIn("10240 MiB free", low_solo["first_blocker"]["reason"])
        self.assertIn("11264 MiB required", low_solo["first_blocker"]["reason"])

        # Solo job with 1 worker and no floor (2 GiB fixed charge) measured at 11 GiB peak:
        # 5 GiB free passes fixed + reserve (5 - 2 = 3 >= 2.4 GiB) yet must wait on the measured peak,
        # while 13 GiB free starts immediately on an empty queue.
        measured_11 = 11 * MIB_PER_GIB
        solo_queue = execution.Queue(self.root / "q-solo-measured", self.root / "h-solo-measured")
        for _ in range(5):
            history.record_memory_peak(solo_queue, "test:digest", sys.platform, 1, measured_11,
                                       total_mib=16 * MIB_PER_GIB)
        solo_peaks = history.read_memory_peaks(solo_queue)
        solo_cand = {"ticket": "q1", "name": "test:digest", "state": "queued", "order": 1, **peer_spec}

        low_free = decide_operation(
            solo_cand, [], capacity_limit=8, memory=_mem(16, 5, rss={}),
            memory_history=solo_peaks, dedicated=False,
        )
        self.assertEqual(low_free["admission_state"], "blocked")
        self.assertEqual(low_free["first_blocker"]["kind"], "memory")
        self.assertEqual(low_free["first_blocker"]["memory_reason"], "available_memory")
        self.assertEqual(low_free["first_blocker"]["measured_peak_mib"], measured_11)
        self.assertIn(f"{measured_11} MiB measured peak", low_free["first_blocker"]["reason"])

        enough_free = decide_operation(
            solo_cand, [], capacity_limit=8, memory=_mem(16, 13, rss={}),
            memory_history=solo_peaks, dedicated=False,
        )
        self.assertEqual(enough_free["admission_state"], "admissible")

    def test_cgroup_v2_and_v1_subtract_reclaimable_file_cache_for_admission(self):
        import verification_lifecycle.memory as memory_mod

        gib = 1 << 30
        # 16 GiB container with 14.5 GiB raw usage, of which 12 GiB is reclaimable inactive_file cache:
        # effective usage is 2.5 GiB -> 13.5 GiB available, so a 2 GiB job is admitted immediately.
        v2_dir = self.root / "cgroup-v2"
        v2_dir.mkdir()
        (v2_dir / "memory.max").write_text(str(16 * gib), encoding="utf-8")
        (v2_dir / "memory.current").write_text(str(int(14.5 * gib)), encoding="utf-8")
        (v2_dir / "memory.stat").write_text(f"anon {int(2.5 * gib)}\ninactive_file {12 * gib}\n", encoding="utf-8")

        v1_dir = self.root / "cgroup-v1"
        v1_dir.mkdir()
        (v1_dir / "memory.limit_in_bytes").write_text(str(16 * gib), encoding="utf-8")
        (v1_dir / "memory.usage_in_bytes").write_text(str(int(14.5 * gib)), encoding="utf-8")
        (v1_dir / "memory.stat").write_text(
            f"cache {12 * gib}\ninactive_file {1 * gib}\ntotal_inactive_file {12 * gib}\n",
            encoding="utf-8",
        )

        missing_dir = self.root / "cgroup-missing"
        meminfo = self.root / "meminfo"
        meminfo.write_text("MemTotal:       67108864 kB\nMemAvailable:   60000000 kB\n", encoding="utf-8")
        cand = {"ticket": "q1", "name": "test:digest", "state": "queued", "workers": 1,
                "locks": ["go"], "shared_locks": ["go"], "order": 1}

        for label, v2_path, v1_path in (
            ("cgroup-v2", v2_dir, missing_dir),
            ("cgroup-v1-total_inactive_file", missing_dir, v1_dir),
        ):
            with self.subTest(case=label), \
                    patch.object(memory_mod, "_MEMINFO_PATH", meminfo), \
                    patch.object(memory_mod, "_PROC_SELF_CGROUP", missing_dir / "cgroup"), \
                    patch.object(memory_mod, "_CGROUP_V2_ROOT", v2_path), \
                    patch.object(memory_mod, "_CGROUP_V1_ROOT", v1_path):
                info = memory_mod.host_memory_mib()
                self.assertEqual(info["total_mib"], 16 * MIB_PER_GIB)
                self.assertEqual(info["available_mib"], int(13.5 * MIB_PER_GIB))
                dec = decide_operation(cand, [], capacity_limit=8, memory={**info, "operation_rss_mib": {}},
                                       dedicated=False)
                self.assertEqual(dec["admission_state"], "admissible")

        # cgroup v1 fallback to inactive_file when total_inactive_file is absent.
        (v1_dir / "memory.stat").write_text(f"inactive_file {12 * gib}\n", encoding="utf-8")
        with patch.object(memory_mod, "_MEMINFO_PATH", meminfo), \
                patch.object(memory_mod, "_PROC_SELF_CGROUP", missing_dir / "cgroup"), \
                patch.object(memory_mod, "_CGROUP_V2_ROOT", missing_dir), \
                patch.object(memory_mod, "_CGROUP_V1_ROOT", v1_dir):
            info = memory_mod.host_memory_mib()
            self.assertEqual(info["available_mib"], int(13.5 * MIB_PER_GIB))

        # Missing memory.stat falls back cleanly to raw memory.current without raising.
        (v2_dir / "memory.stat").unlink()
        with patch.object(memory_mod, "_MEMINFO_PATH", meminfo), \
                patch.object(memory_mod, "_PROC_SELF_CGROUP", missing_dir / "cgroup"), \
                patch.object(memory_mod, "_CGROUP_V2_ROOT", v2_dir), \
                patch.object(memory_mod, "_CGROUP_V1_ROOT", missing_dir):
            info = memory_mod.host_memory_mib()
            self.assertEqual(info["total_mib"], 16 * MIB_PER_GIB)
            self.assertEqual(info["available_mib"], int(1.5 * MIB_PER_GIB))

    def test_measured_peak_scoped_to_host_size_and_impossible_peak_is_unschedulable(self):
        # Measurements recorded on a 64 GiB host do not apply on a 16 GiB host.
        q_sized = execution.Queue(self.root / "q-sized", self.root / "h-sized")
        for _ in range(5):
            history.record_memory_peak(q_sized, "test:digest", sys.platform, 1, 20 * MIB_PER_GIB,
                                       total_mib=64 * MIB_PER_GIB)
        sized_peaks = history.read_memory_peaks(q_sized)
        cand = {"ticket": "q1", "name": "test:digest", "state": "queued", "workers": 1,
                "locks": ["go"], "shared_locks": ["go"], "order": 1}
        dec_16 = decide_operation(
            cand, [], capacity_limit=8, memory=_mem(16, 14, rss={}),
            memory_history=sized_peaks, dedicated=False,
        )
        self.assertEqual(dec_16["admission_state"], "admissible")
        self.assertEqual(dec_16["memory_source"], "worker_default")

        # A measured peak larger than the host forces the stage to run alone, never permanently impossible:
        # alone with sufficient memory it starts at full budget; beside a neighbor it waits.
        q_huge = execution.Queue(self.root / "q-huge", self.root / "h-huge")
        for _ in range(5):
            history.record_memory_peak(q_huge, "test:digest", sys.platform, 1, 18 * MIB_PER_GIB,
                                       total_mib=16 * MIB_PER_GIB)
        huge_peaks = history.read_memory_peaks(q_huge)
        dec_huge = decide_operation(
            cand, [], capacity_limit=8, memory=_mem(16, 14, rss={}),
            memory_history=huge_peaks, dedicated=False,
        )
        self.assertEqual(dec_huge["admission_state"], "admissible")
        self.assertEqual(dec_huge["planned_memory_mib"], memory_budget_mib(16 * MIB_PER_GIB))
        neighbor = [{"ticket": "r1", "name": "comments:check", "state": "running", "workers": 1,
                     "locks": ["docs"], "shared_locks": ["docs"], "memory_mib": 2048, "order": 0}]
        dec_neighbor = decide_operation(
            cand, neighbor, capacity_limit=8, memory=_mem(16, 14, rss={"r1": 512}),
            memory_history=huge_peaks, dedicated=False,
        )
        self.assertEqual(dec_neighbor["admission_state"], "blocked")
        self.assertEqual(dec_neighbor["first_blocker"]["memory_reason"], "budget")

    def test_cgroup_hierarchy_walks_ancestors_and_selects_tightest_limit_with_own_usage(self):
        import verification_lifecycle.memory as memory_mod

        gib = 1 << 30
        v2_root = self.root / "hier-v2"
        runner_dir = v2_root / "runner"
        job_dir = runner_dir / "job"
        job_dir.mkdir(parents=True)
        (v2_root / "memory.max").write_text(str(64 * gib), encoding="utf-8")
        (v2_root / "memory.current").write_text(str(10 * gib), encoding="utf-8")
        (runner_dir / "memory.max").write_text(str(16 * gib), encoding="utf-8")
        (runner_dir / "memory.current").write_text(str(12 * gib), encoding="utf-8")
        (runner_dir / "memory.stat").write_text(f"inactive_file {10 * gib}\n", encoding="utf-8")
        (job_dir / "memory.max").write_text("max\n", encoding="utf-8")
        (job_dir / "memory.current").write_text(str(1 * gib), encoding="utf-8")

        proc_cg = self.root / "proc-self-cgroup"
        proc_cg.write_text("0::/runner/job\n", encoding="utf-8")
        meminfo = self.root / "hier-meminfo"
        meminfo.write_text("MemTotal:       67108864 kB\nMemAvailable:   60000000 kB\n", encoding="utf-8")
        missing = self.root / "hier-missing"

        # Parent /runner (16 GiB, effective usage 2 GiB -> 14 GiB available) is tighter than root (64 GiB) and leaf (max).
        with patch.object(memory_mod, "_MEMINFO_PATH", meminfo), \
                patch.object(memory_mod, "_PROC_SELF_CGROUP", proc_cg), \
                patch.object(memory_mod, "_CGROUP_V2_ROOT", v2_root), \
                patch.object(memory_mod, "_CGROUP_V1_ROOT", missing):
            info = memory_mod.host_memory_mib()
            self.assertEqual(info["total_mib"], 16 * MIB_PER_GIB)
            self.assertEqual(info["available_mib"], 14 * MIB_PER_GIB)

        # When leaf /runner/job has a tighter 12 GiB limit (2 GiB used -> 10 GiB free) while parent /runner
        # is nearly full (15 of 16 GiB used -> 1 GiB free), total is 12 GiB and free is 1 GiB so a 2 GiB job waits.
        (runner_dir / "memory.max").write_text(str(16 * gib), encoding="utf-8")
        (runner_dir / "memory.current").write_text(str(15 * gib), encoding="utf-8")
        (runner_dir / "memory.stat").write_text("inactive_file 0\n", encoding="utf-8")
        (job_dir / "memory.max").write_text(str(12 * gib), encoding="utf-8")
        (job_dir / "memory.current").write_text(str(2 * gib), encoding="utf-8")
        (job_dir / "memory.stat").write_text("inactive_file 0\n", encoding="utf-8")
        cand_2g = {"ticket": "q2g", "name": "test:digest", "state": "queued", "workers": 1,
                   "locks": ["go"], "shared_locks": ["go"], "order": 1}
        with patch.object(memory_mod, "_MEMINFO_PATH", meminfo), \
                patch.object(memory_mod, "_PROC_SELF_CGROUP", proc_cg), \
                patch.object(memory_mod, "_CGROUP_V2_ROOT", v2_root), \
                patch.object(memory_mod, "_CGROUP_V1_ROOT", missing):
            info = memory_mod.host_memory_mib()
            self.assertEqual(info["total_mib"], 12 * MIB_PER_GIB)
            self.assertEqual(info["available_mib"], 1 * MIB_PER_GIB)
            dec = decide_operation(cand_2g, [], capacity_limit=8, memory={**info, "operation_rss_mib": {}},
                                   dedicated=False)
            self.assertEqual(dec["admission_state"], "blocked")
            self.assertEqual(dec["first_blocker"]["memory_reason"], "available_memory")

        # Same parent-tighter-free rule on cgroup v1 (parent 15/16 GiB, own 2/12 GiB).
        v1_root = self.root / "hier-v1"
        v1_runner = v1_root / "runner"
        v1_job = v1_runner / "job"
        v1_job.mkdir(parents=True)
        (v1_runner / "memory.limit_in_bytes").write_text(str(16 * gib), encoding="utf-8")
        (v1_runner / "memory.usage_in_bytes").write_text(str(15 * gib), encoding="utf-8")
        (v1_runner / "memory.stat").write_text("total_inactive_file 0\n", encoding="utf-8")
        (v1_job / "memory.limit_in_bytes").write_text(str(12 * gib), encoding="utf-8")
        (v1_job / "memory.usage_in_bytes").write_text(str(2 * gib), encoding="utf-8")
        (v1_job / "memory.stat").write_text("total_inactive_file 0\n", encoding="utf-8")
        proc_cg_v1 = self.root / "proc-self-cgroup-v1"
        proc_cg_v1.write_text("1:memory:/runner/job\n", encoding="utf-8")
        with patch.object(memory_mod, "_MEMINFO_PATH", meminfo), \
                patch.object(memory_mod, "_PROC_SELF_CGROUP", proc_cg_v1), \
                patch.object(memory_mod, "_CGROUP_V2_ROOT", missing), \
                patch.object(memory_mod, "_CGROUP_V1_ROOT", v1_root):
            info_v1 = memory_mod.host_memory_mib()
            self.assertEqual(info_v1["total_mib"], 12 * MIB_PER_GIB)
            self.assertEqual(info_v1["available_mib"], 1 * MIB_PER_GIB)
            dec_v1 = decide_operation(cand_2g, [], capacity_limit=8, memory={**info_v1, "operation_rss_mib": {}},
                                      dedicated=False)
            self.assertEqual(dec_v1["admission_state"], "blocked")
            self.assertEqual(dec_v1["first_blocker"]["memory_reason"], "available_memory")

    def test_continuation_stage_stores_max_peak_across_parts_or_none_when_part_missing(self):
        import types
        import verification_execute as vexec

        def _run_two_parts(tag, peak_part1, peak_part2):
            q = execution.Queue(self.root / f"q-{tag}", self.root / f"h-{tag}")
            batch_dir = self.root / f"batch-{tag}"
            batch_dir.mkdir()
            (batch_dir / "s1.log").write_text("", encoding="utf-8")
            cont_path = batch_dir / "cont.json"
            cont_path.write_text(json.dumps({"next": True}), encoding="utf-8")
            executor = types.SimpleNamespace(
                queue=q, directory=batch_dir, continuations={}, stages=[], cache={},
                finished=set(), interested=lambda c: True, history={}, memory_peaks={},
            )
            stage_spec = {"kind": "task", "name": "coverage:changes", "arguments": ["coverage:changes"]}
            job1 = {
                "first": stage_spec, "key": "task:coverage:changes", "packages": [],
                "result": {"stage_id": "stage-001", "names": ["coverage:changes"], "workers": 4,
                           "started_at": 10.0, "finished_at": 20.0, "consumers": ["r1"], "log": str(batch_dir / "s1.log")},
                "result_path": batch_dir / "s1.json", "events_path": batch_dir / "s1.events",
                "events": types.SimpleNamespace(failures=lambda: {}), "failures": {},
                "future": types.SimpleNamespace(result=lambda: 0),
                "reservation": types.SimpleNamespace(entry={"requested_max": 4, "admitted_workers": 4},
                                                     peak_rss_mib=peak_part1),
                "needs": [], "continued_from": None, "continuation_path": cont_path,
            }
            with patch("verification_lifecycle.memory.host_memory_mib",
                       return_value={"total_mib": 32 * MIB_PER_GIB}):
                vexec.Executor.publish_stage(executor, job1)
                self.assertIn("task:coverage:changes", executor.continuations)
                cont_path.unlink()
                job2 = {
                    **job1,
                    "result": {**job1["result"], "stage_id": "stage-002", "started_at": 25.0, "finished_at": 30.0},
                    "reservation": types.SimpleNamespace(entry={"requested_max": 4, "admitted_workers": 4},
                                                         peak_rss_mib=peak_part2),
                    "continued_from": executor.continuations.pop("task:coverage:changes"),
                }
                vexec.Executor.publish_stage(executor, job2)
            return history.read_memory_peaks(q)

        # Part 1 higher (11000 MiB) than part 2 (2000 MiB): stores 11000 MiB.
        peaks_max = _run_two_parts("max", 11000, 2000)
        key = history.memory_peak_key("coverage:changes", sys.platform, 4, 32 * MIB_PER_GIB)
        self.assertEqual(peaks_max[key]["samples"], [11000])

        # Part 2 missing peak (None): stores no memory peak sample.
        peaks_missing = _run_two_parts("missing", 11000, None)
        self.assertEqual(peaks_missing, {})

    def test_standalone_run_records_host_sized_memory_peak(self):
        q = execution.Queue(self.root / "standalone-q", self.root / "standalone-h")
        spec = {"workers": 1, "locks": ["go"], "shared_locks": ["go"]}
        clean_env = {k: v for k, v in os.environ.items()
                     if k not in ("PW_TEST_EXECUTION_ROOT", "PW_TEST_EXECUTION_TICKET",
                                  "PW_TEST_EXECUTION_FD", "PW_TEST_RESOURCE_FD")}
        clean_env["PW_TEST_WORKERS"] = "1"
        mem_info = _mem(32, 24)
        with patch.dict(os.environ, clean_env, clear=True), \
                patch("verification_lifecycle.memory.host_memory_mib", return_value=mem_info), \
                patch.object(execution, "process_tree_rss_mib", return_value=1500), \
                patch("verification_lifecycle.admission.host_memory_mib", return_value=mem_info):
            code = execution.run(
                q, "standalone:check", [sys.executable, "-c", "pass"], spec=spec, record=True,
            )
        self.assertEqual(code, 0)
        peaks = history.read_memory_peaks(q)
        sized_key = history.memory_peak_key("standalone:check", sys.platform, 1, 32 * MIB_PER_GIB)
        self.assertEqual(list(peaks.keys()), [sized_key])
        self.assertEqual(peaks[sized_key]["samples"], [1500])

    def test_unfit_width_is_filtered_out_and_measured_peak_runs_alone_never_impossible(self):
        # 6 GiB host (reserve 2 GiB, budget 4 GiB): coverage:changes permits widths 3 (6 GiB fixed > 4 GiB budget)
        # and 2 (4 GiB fixed <= 4 GiB budget). Width 2 has a measured peak above host memory (8 GiB > 6 GiB).
        total_6 = 6 * MIB_PER_GIB
        q = execution.Queue(self.root / "q-widths", self.root / "h-widths")
        for _ in range(5):
            history.record_memory_peak(q, "coverage:changes", sys.platform, 2, 8 * MIB_PER_GIB, total_mib=total_6)
        peaks = history.read_memory_peaks(q)
        cand = {"ticket": "q1", "name": "coverage:changes", "state": "queued", "workers": 3, "floor": 2,
                "locks": ["go"], "shared_locks": ["go"], "order": 1}

        # Alone with enough free memory: width 3 is never tried; width 2 runs alone (never waits forever).
        solo = decide_operation(cand, [], capacity_limit=8, memory=_mem(6, 6, rss={}),
                                memory_history=peaks, dedicated=False)
        self.assertEqual(solo["admission_state"], "admissible")
        self.assertEqual(solo["planned_grant"], 2)

        # With a neighbor running, width 2 waits for the neighbor instead of overlapping.
        neighbor = [{"ticket": "r1", "name": "comments:check", "state": "running", "workers": 1,
                     "locks": ["docs"], "shared_locks": ["docs"], "memory_mib": 2048, "order": 0}]
        beside = decide_operation(cand, neighbor, capacity_limit=8, memory=_mem(6, 5, rss={"r1": 256}),
                                  memory_history=peaks, dedicated=False)
        self.assertEqual(beside["admission_state"], "blocked")
        self.assertEqual(beside["first_blocker"]["memory_reason"], "budget")

    def test_property_solo_schedulable_stage_with_enough_memory_never_waits(self):
        import random

        rng = random.Random(20261226)
        for case_idx in range(60):
            total_gib = rng.choice([6, 8, 12, 16, 24, 32])
            total_mib = total_gib * MIB_PER_GIB
            cap = rng.choice([2, 4, 6, 8, 12])
            max_w = rng.randint(1, cap)
            floor_w = rng.randint(1, max_w)
            cand = {"ticket": "q1", "name": "test:digest", "state": "queued",
                    "workers": max_w, "floor": floor_w,
                    "locks": ["go"], "shared_locks": ["go"], "order": 1}
            q = execution.Queue(self.root / f"prop-q-{case_idx}", self.root / f"prop-h-{case_idx}")
            for w in range(floor_w, max_w + 1):
                if rng.random() < 0.7:
                    peak = rng.choice([1024, total_mib // 2, total_mib, total_mib + 4096])
                    for _ in range(5):
                        history.record_memory_peak(q, "test:digest", sys.platform, w, peak, total_mib=total_mib)
            peaks = history.read_memory_peaks(q)
            mem = _mem(total_gib, total_gib, rss={})
            dec = decide_operation(cand, [], capacity_limit=cap, memory=mem,
                                   memory_history=peaks, dedicated=False)
            if check_schedulable(cand, capacity_limit=cap, memory=mem, dedicated=False) is None:
                self.assertEqual(dec["admission_state"], "admissible",
                                 f"solo schedulable stage waited: total={total_gib}GiB max={max_w} floor={floor_w} dec={dec}")
            else:
                self.assertEqual(dec["admission_state"], "unschedulable")

    def test_solo_measured_peak_checks_work_when_process_table_unreadable(self):
        total_16 = 16 * MIB_PER_GIB
        cand = {"ticket": "q1", "name": "test:digest", "state": "queued", "workers": 1,
                "locks": ["go"], "shared_locks": ["go"], "order": 1}

        # History above free memory: unknown RSS (rss=None) matches known RSS (rss={}).
        q_wait = execution.Queue(self.root / "q-unreadable-wait", self.root / "h-unreadable-wait")
        for _ in range(5):
            history.record_memory_peak(q_wait, "test:digest", sys.platform, 1, 11 * MIB_PER_GIB, total_mib=total_16)
        peaks_wait = history.read_memory_peaks(q_wait)
        wait_readable = decide_operation(cand, [], capacity_limit=8, memory=_mem(16, 5, rss={}),
                                         memory_history=peaks_wait, dedicated=False)
        wait_unreadable = decide_operation(cand, [], capacity_limit=8, memory=_mem(16, 5, rss=None),
                                           memory_history=peaks_wait, dedicated=False)
        self.assertEqual(wait_unreadable["admission_state"], "blocked")
        self.assertEqual(wait_unreadable["first_blocker"], wait_readable["first_blocker"])

    def test_runner_recorded_rss_attribution_with_two_recorded_and_one_missing_or_stale(self):
        import verification_lifecycle.memory as memory_mod

        now = 1000.0
        r1 = {"ticket": "r1", "state": "running", "current_rss_mib": 1200, "rss_sampled_at": now - 1.0}
        r2 = {"ticket": "r2", "state": "running", "current_rss_mib": 2400.2, "rss_sampled_at": now - 2.0}
        # Two running stages with fresh recorded values -> attributed without scanning processes.
        with patch.object(memory_mod, "process_table", side_effect=AssertionError("must not scan processes")):
            self.assertEqual(memory_mod.attribute_running_rss([r1, r2], now=now), {"r1": 1200, "r2": 2401})

            # Adding a third running stage without a measurement returns None ("not known").
            r3_missing = {"ticket": "r3", "state": "running"}
            self.assertIsNone(memory_mod.attribute_running_rss([r1, r2, r3_missing], now=now))

            # Stale measurement older than RSS_STALE_SECONDS (5 * RSS_SAMPLE_INTERVAL_SECONDS) returns None.
            r3_stale = {"ticket": "r3", "state": "running", "current_rss_mib": 500,
                        "rss_sampled_at": now - memory_mod.RSS_STALE_SECONDS - 0.1}
            self.assertIsNone(memory_mod.attribute_running_rss([r1, r2, r3_stale], now=now))

    def _publish_stage_with_reservation(self, reservation):
        import types
        import verification_execute as vexec

        batch_dir = self.root / "batch-publish-admitted"
        batch_dir.mkdir(exist_ok=True)
        log_path = batch_dir / "s1.log"
        log_path.write_text("", encoding="utf-8")
        executor = types.SimpleNamespace(
            queue=reservation.queue, directory=batch_dir, continuations={}, stages=[], cache={},
            finished=set(), interested=lambda c: True, history={}, memory_peaks={},
            running={},
        )
        stage_spec = {"kind": "task", "name": "test:digest", "arguments": ["test:digest"]}
        result = {"stage_id": "stage-001", "names": ["test:digest"], "workers": 4,
                  "consumers": ["r1"], "log": str(log_path)}
        job = {
            "first": stage_spec, "key": "task:test:digest", "packages": [],
            "result": result, "result_path": batch_dir / "s1.json",
            "events_path": batch_dir / "s1.events",
            "events": types.SimpleNamespace(failures=lambda: {}), "failures": {},
            "future": types.SimpleNamespace(result=lambda: 0),
            "reservation": reservation, "needs": [],
            "continued_from": None, "continuation_path": None,
        }
        vexec.Executor.publish_stage(executor, job)
        return result

    def test_decision_under_queue_lock_starts_zero_subprocesses_and_reads_zero_process_lists(self):
        import contextlib
        import verification_lifecycle.memory as memory_mod

        q = execution.Queue(self.root / "q-nolock-io", self.root / "h-nolock-io")
        mem_32 = _mem(32, 24)
        mem_32.pop("operation_rss_mib", None)

        in_lock = {"depth": 0}
        counts = {"subprocess": 0, "process_table": 0, "host_memory": 0}
        real_locked = q.locked

        @contextlib.contextmanager
        def _tracked_locked():
            with real_locked():
                in_lock["depth"] += 1
                try:
                    yield
                finally:
                    in_lock["depth"] -= 1

        real_run = subprocess.run
        real_popen = subprocess.Popen

        def _counted_run(*args, **kwargs):
            if in_lock["depth"] > 0:
                counts["subprocess"] += 1
            return real_run(*args, **kwargs)

        def _counted_popen(*args, **kwargs):
            if in_lock["depth"] > 0:
                counts["subprocess"] += 1
            return real_popen(*args, **kwargs)

        def _counted_proc_table():
            if in_lock["depth"] > 0:
                counts["process_table"] += 1
            raise AssertionError("decision must not read process list")

        def _counted_host_mem():
            if in_lock["depth"] > 0:
                counts["host_memory"] += 1
            return dict(mem_32)

        for _ in range(5):
            history.record_memory_peak(q, "test:digest", sys.platform, 4, 8192, total_mib=32 * MIB_PER_GIB)
        q.locked = _tracked_locked
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "8", "PW_TEST_HOST": "shared"}), \
                patch("subprocess.run", side_effect=_counted_run), \
                patch("subprocess.Popen", side_effect=_counted_popen), \
                patch.object(memory_mod, "process_table", side_effect=_counted_proc_table), \
                patch.object(memory_mod, "host_memory_mib", side_effect=_counted_host_mem), \
                patch("verification_lifecycle.admission.host_memory_mib", side_effect=_counted_host_mem):
            with resources.Reservation(q, execution.lock_file, "b1", "test:digest",
                                       {"locks": ["go"], "shared_locks": ["go"], "workers": 4}, 8, order=1) as r1, \
                    resources.Reservation(q, execution.lock_file, "b2", "test:digest",
                                          {"locks": ["go"], "shared_locks": ["go"], "workers": 4}, 8, order=2) as r2:
                self.assertTrue(r1.try_acquire())
                self.assertEqual(r1.entry["admitted_memory_mib"], 10240)
                self.assertEqual(r1.entry["admitted_memory_source"], "observed_peak")
                r1.record_rss(1024)
                self.assertTrue(r2.try_acquire())
                self.assertIsNotNone(r1.release_excess(2))
                # Live accounting updates to width 2's default while the admitted pair stays intact.
                self.assertEqual(r1.entry["memory_mib"], 4096)
                self.assertEqual(r1.entry["memory_source"], "worker_default")
                self.assertEqual(r1.entry["admitted_memory_mib"], 10240)
                self.assertEqual(r1.entry["admitted_memory_source"], "observed_peak")
                self.assertIsNotNone(r2.release_excess(2, mem_ctx={"total_mib": 32 * MIB_PER_GIB}))
                published = self._publish_stage_with_reservation(r1)
                self.assertEqual(published["memory_mib"], 10240)
                self.assertEqual(published["memory_source"], "observed_peak")
        self.assertEqual(counts, {"subprocess": 0, "process_table": 0, "host_memory": 0})

    def test_every_catalog_operation_alone_across_host_sizes_is_admitted_or_unschedulable_never_waits(self):
        from verification_plan import catalog

        cat = catalog()
        for cpus in (1, 2, 3, 4, 6, 8, 12, 16, 24, 32, 48):
            for total_gib in (4, 6, 8, 12, 16, 24, 32, 64, 128, 256):
                total_mib = total_gib * MIB_PER_GIB
                reserve_mib = system_reserve_mib(total_mib)
                cap = max(1, min(cpus * 3 // 4, total_gib // 2))
                for used_label, used_mib in (
                    ("none", 0),
                    ("half_reserve", reserve_mib // 2),
                    ("full_reserve", reserve_mib),
                ):
                    avail_mib = total_mib - used_mib
                    mem = {
                        "total_mib": total_mib,
                        "available_mib": avail_mib,
                        "reserve_mib": reserve_mib,
                        "budget_mib": memory_budget_mib(total_mib),
                        "critical_pressure": False,
                        "operation_rss_mib": {},
                    }
                    for name, spec in cat["resources"].items():
                        workers = spec["workers"]
                        if workers == "shared":
                            w = max(1, cap // 2)
                        elif workers == "quarter":
                            w = max(1, cap // 4)
                        elif workers == "all":
                            w = cap
                        else:
                            w = workers
                        if spec.get("ceiling") is not None:
                            w = min(w, spec["ceiling"])
                        w = min(w, cap)
                        cand = {
                            **resources.allocated_resources(spec, workers=w),
                            "ticket": f"q-{name}", "name": name, "state": "queued", "order": 1,
                        }
                        if "floor" in spec:
                            cand["floor"] = spec["floor"]
                        dec = decide_operation(cand, [], capacity_limit=cap, memory=mem, dedicated=False)
                        self.assertIn(
                            dec["admission_state"], ("admissible", "unschedulable"),
                            f"solo catalog operation waited: cpus={cpus} total={total_gib}GiB "
                            f"used={used_label} cap={cap} op={name} w={w} dec={dec}",
                        )
        # Also verify with measured-peak history across none / half-reserve / full-reserve non-queue usage.
        for total_gib in (4, 8, 16, 32, 64):
            total_mib = total_gib * MIB_PER_GIB
            reserve_mib = system_reserve_mib(total_mib)
            q_hist = execution.Queue(self.root / f"sweep-q-{total_gib}", self.root / f"sweep-h-{total_gib}")
            for w in (1, 2, 4):
                for _ in range(5):
                    history.record_memory_peak(
                        q_hist, "test:digest", sys.platform, w, total_mib + 2048, total_mib=total_mib,
                    )
            peaks = history.read_memory_peaks(q_hist)
            for used_mib in (0, reserve_mib // 2, reserve_mib):
                mem = {
                    "total_mib": total_mib,
                    "available_mib": total_mib - used_mib,
                    "reserve_mib": reserve_mib,
                    "budget_mib": memory_budget_mib(total_mib),
                    "critical_pressure": False,
                    "operation_rss_mib": {},
                }
                for w in (1, 2, 4):
                    cand = {"ticket": "q-hist", "name": "test:digest", "state": "queued",
                            "workers": w, "locks": ["go"], "shared_locks": ["go"], "order": 1}
                    dec = decide_operation(cand, [], capacity_limit=8, memory=mem,
                                           memory_history=peaks, dedicated=False)
                    self.assertIn(dec["admission_state"], ("admissible", "unschedulable"))

    def test_memory_workers_respects_linux_cgroup_limit(self):
        import verification_lifecycle.memory as memory_mod

        with patch.object(sys, "platform", "linux"), \
                patch.object(os, "sysconf", side_effect=[4096, (128 << 30) // 4096]), \
                patch.object(memory_mod, "_cgroup_memory_limits", return_value=(16 << 30, 12 << 30)):
            self.assertEqual(resources.memory_workers(), 8)


if __name__ == "__main__":
    unittest.main()
