"""Dynamic active-batch ceiling, Linux IO pressure hysteresis, and cold-build throttling tests."""

import importlib.util
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

SCRIPTS = Path(__file__).resolve().parents[2]
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))

import verification_batch as batch
from verification_lifecycle.admission import (
    batch_limit,
    can_start_capture,
    decide_operation,
    decide_request,
    plan_batch_prefix,
)
from verification_lifecycle import io_pressure
from verification_lifecycle.memory import MIB_PER_GIB, memory_budget_mib, system_reserve_mib
from verification_lifecycle.queue_replay import replay

_SPEC = importlib.util.spec_from_file_location("test_execution_fs05", SCRIPTS / "test-execution.py")
execution = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(execution)


def _mem(total_gib, available_gib=None, *, rss=None):
    total_mib = int(total_gib * MIB_PER_GIB)
    avail_mib = int((total_gib if available_gib is None else available_gib) * MIB_PER_GIB)
    return {
        "total_mib": total_mib,
        "available_mib": avail_mib,
        "reserve_mib": system_reserve_mib(total_mib),
        "budget_mib": memory_budget_mib(total_mib),
        "critical_pressure": False,
        "operation_rss_mib": {} if rss is None else rss,
    }


def _healthy_samples(start=0.0, avg60=1.5):
    return [{"at": start + 15.0 * step, "avg60": avg60} for step in range(5)]


def _eval_samples(samples, *, now, platform_name="linux", dedicated=False):
    state = io_pressure.initial_io_state()
    for item in samples:
        state = io_pressure.advance_io_state(state, item["at"], item["avg60"])
    return io_pressure.evaluate_stored_io_state(
        state, now=now, platform_name=platform_name, dedicated=dedicated,
    )


def _batch_entry(index, *, phase="execution"):
    return {
        "ticket": f"{index:020d}-batch",
        "kind": "batch",
        "state": "running",
        "phase": phase,
        "name": f"batch-{index}",
        "members": [f"{index:020d}-req"],
        "workers": 1,
        "queued_at": float(index),
    }


def _request_entry(index, *, compat="c1", stage_name="comments:check", locks=("docs",),
                   shared_locks=("docs",), workers=1, cold_build=None):
    admission = {
        "name": stage_name,
        "locks": list(locks),
        "shared_locks": list(shared_locks),
        "workers": workers,
        "memory_mib": workers * 2048,
        "memory_source": "worker_default",
    }
    if cold_build is not None:
        admission["cold_build"] = cold_build
    return {
        "ticket": f"{index:020d}-req",
        "kind": "request",
        "state": "queued",
        "name": stage_name,
        "compatibility": compat,
        "workers": workers,
        "queued_at": float(index),
        "order": int(index * 1_000_000_000),
        "admissions": [admission],
        "admission": admission,
        "plan": {"names": [stage_name], "stages": [{"name": stage_name, "kind": "task"}]},
    }


class BatchAdmissionIoTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="batch-io-")
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.queue = execution.Queue(self.root / "queue", self.root / "history")

    def test_batch_limit_across_slot_counts_platforms_and_dedicated(self):
        healthy = _eval_samples(
            _healthy_samples(0.0, 2.0), now=60.0, platform_name="linux", dedicated=False,
        )
        self.assertTrue(healthy["expansion_allowed"])
        expected_linux_healthy = {
            3: 8,
            6: 8,
            8: 8,
            12: 8,
            24: 8,
            36: 12,
            48: 16,
        }
        for slots, expected in expected_linux_healthy.items():
            with self.subTest(slots=slots, case="linux_healthy"):
                self.assertEqual(
                    batch_limit(capacity_limit=slots, io_state=healthy, dedicated=False, platform_name="linux"),
                    expected,
                )
            with self.subTest(slots=slots, case="darwin_unchanged"):
                self.assertEqual(
                    batch_limit(capacity_limit=slots, io_state=healthy, dedicated=False, platform_name="darwin"),
                    8,
                )
            with self.subTest(slots=slots, case="dedicated_unchanged"):
                self.assertEqual(
                    batch_limit(capacity_limit=slots, io_state=healthy, dedicated=True, platform_name="linux"),
                    8,
                )

    def test_io_pressure_hysteresis_startup_window_gaps_and_lost_telemetry(self):
        # Startup requires 60 continuous seconds below 5% with gaps <= 15s.
        warming = _eval_samples(
            [{"at": 0.0, "avg60": 1.0}, {"at": 15.0, "avg60": 1.0},
             {"at": 30.0, "avg60": 1.0}, {"at": 45.0, "avg60": 1.0}],
            now=45.0, platform_name="linux",
        )
        self.assertFalse(warming["expansion_allowed"])
        self.assertFalse(warming["io_pressured"])
        self.assertEqual(warming["reason"], "warming_window")

        # At 60s continuous <5% -> expansion enabled.
        samples = _healthy_samples(0.0, 2.0)
        ready = _eval_samples(samples, now=60.0, platform_name="linux")
        self.assertTrue(ready["expansion_allowed"])
        self.assertFalse(ready["io_pressured"])

        # Hysteresis band [5%, 10%): stays expanded until >= 10%.
        band_high = _eval_samples(
            [*samples, {"at": 70.0, "avg60": 9.9}], now=70.0, platform_name="linux",
        )
        self.assertTrue(band_high["expansion_allowed"])
        self.assertFalse(band_high["io_pressured"])

        # Reaching 10.0% disables expansion and activates IO pressure.
        pressured_samples = [*samples, {"at": 70.0, "avg60": 10.0}]
        pressured = _eval_samples(pressured_samples, now=70.0, platform_name="linux")
        self.assertFalse(pressured["expansion_allowed"])
        self.assertTrue(pressured["io_pressured"])
        self.assertEqual(batch_limit(capacity_limit=48, io_state=pressured, dedicated=False, platform_name="linux"), 8)

        # Dropping to 5.0% (not < 5%) keeps pressure active and does not start recovery.
        still_pressured = _eval_samples(
            [*pressured_samples, {"at": 80.0, "avg60": 5.0}], now=80.0, platform_name="linux",
        )
        self.assertFalse(still_pressured["expansion_allowed"])
        self.assertTrue(still_pressured["io_pressured"])

        # A gap > 15s (16s) breaks the recovery window.
        gapped = _eval_samples(
            [*pressured_samples,
             {"at": 80.0, "avg60": 2.0}, {"at": 95.0, "avg60": 2.0},
             {"at": 111.0, "avg60": 2.0}, {"at": 126.0, "avg60": 2.0}, {"at": 141.0, "avg60": 2.0}],
            now=141.0, platform_name="linux",
        )
        self.assertFalse(gapped["expansion_allowed"])
        self.assertTrue(gapped["io_pressured"])

        # Full 60s recovery below 5% with <=15s gaps restores expansion and clears pressure.
        recovered = _eval_samples(
            [*pressured_samples, *_healthy_samples(80.0, 4.9)],
            now=140.0, platform_name="linux",
        )
        self.assertTrue(recovered["expansion_allowed"])
        self.assertFalse(recovered["io_pressured"])

        # Stale telemetry (>15s old) drops expansion back to 8; lost telemetry after pressure stays conservative.
        stale = _eval_samples(samples, now=76.0, platform_name="linux")
        self.assertFalse(stale["expansion_allowed"])
        self.assertEqual(stale["reason"], "stale_telemetry")
        lost_after_pressure = _eval_samples(
            [*pressured_samples, {"at": 80.0, "avg60": None}], now=80.0, platform_name="linux",
        )
        self.assertFalse(lost_after_pressure["expansion_allowed"])
        self.assertTrue(lost_after_pressure["io_pressured"])

    def test_psi_file_reading_and_queue_lock_persistence(self):
        psi_file = self.root / "pressure-io"
        psi_file.write_text(
            "some avg10=1.20 avg60=3.45 avg300=2.10 total=12345\n"
            "full avg10=0.00 avg60=0.10 avg300=0.05 total=100\n",
            encoding="utf-8",
        )
        with patch.object(io_pressure, "_IO_PSI_PATH", psi_file):
            self.assertAlmostEqual(io_pressure.read_io_some_avg60(), 3.45)
            for step in range(5):
                with self.queue.locked():
                    state = io_pressure.record_io_sample(
                        self.queue, now=1000.0 + 15.0 * step, platform_name="linux", dedicated=False,
                    )
            self.assertTrue(state["expansion_allowed"])
            persisted = io_pressure.read_io_state(
                self.queue, now=1060.0, platform_name="linux", dedicated=False,
            )
            self.assertTrue(persisted["expansion_allowed"])
            self.assertAlmostEqual(persisted["avg60"], 3.45)

    def test_ceiling_drop_never_evicts_active_batches_and_ninth_batch_names_real_blocker(self):
        mem_128 = _mem(128, 120)
        healthy = _eval_samples(_healthy_samples(0.0, 1.0), now=60.0, platform_name="linux")
        pressured = _eval_samples(
            [*_healthy_samples(0.0, 1.0), {"at": 70.0, "avg60": 12.0}], now=70.0, platform_name="linux",
        )

        # 8 active batches on a 48-slot host with healthy IO (ceiling 16) + 2 compatible queued requests:
        # the 9th batch starts and preserves coalescing.
        active_8 = [_batch_entry(i) for i in range(1, 9)]
        req_9a = _request_entry(9, compat="same")
        req_9b = _request_entry(10, compat="same")
        prefix = plan_batch_prefix(
            active_8 + [req_9a, req_9b], [], capacity_limit=48, memory=mem_128,
            io_state=healthy, dedicated=False, platform_name="linux", now=60.0,
        )
        self.assertEqual([m["ticket"] for m in prefix], [req_9a["ticket"], req_9b["ticket"]])
        dec_9 = decide_request(
            req_9a, active_8 + [req_9a, req_9b], [], capacity_limit=48, memory=mem_128,
            io_state=healthy, dedicated=False, platform_name="linux", now=60.0,
        )
        self.assertEqual(dec_9["admission_state"], "admissible")
        self.assertEqual(dec_9["batch_limit"], 16)

        # Same 8 active batches under IO pressure -> ceiling drops to 8, 9th blocked on batch_limit.
        dec_9_pressured = decide_request(
            req_9a, active_8 + [req_9a], [], capacity_limit=48, memory=mem_128,
            io_state=pressured, dedicated=False, platform_name="linux", now=70.0,
        )
        self.assertEqual(dec_9_pressured["admission_state"], "blocked")
        self.assertEqual(dec_9_pressured["first_blocker"]["kind"], "batch_limit")
        self.assertEqual(dec_9_pressured["first_blocker"]["batch_limit"], 8)

        # Ceiling drops below active count (12 active on 36-slot host, ceiling drops to 8):
        # no active batch is evicted; existing light stage can still run; 13th request blocked on batch_limit.
        active_12 = [_batch_entry(i) for i in range(1, 13)]
        req_13 = _request_entry(13, compat="c13")
        dec_13 = decide_request(
            req_13, active_12 + [req_13], [], capacity_limit=36, memory=mem_128,
            io_state=pressured, dedicated=False, platform_name="linux", now=70.0,
        )
        self.assertEqual(dec_13["first_blocker"]["kind"], "batch_limit")
        self.assertEqual(dec_13["first_blocker"]["active_batches"], 12)
        self.assertEqual(dec_13["first_blocker"]["batch_limit"], 8)

        # Blocked 9th batch with healthy IO (ceiling 16) identifies its REAL resource/capture blocker.
        full_workers = [{
            "ticket": "r-busy", "batch": active_8[0]["ticket"], "name": "test:digest",
            "state": "running", "workers": 48, "locks": ["go"], "shared_locks": ["go"],
            "memory_mib": 4096, "order": 1,
        }]
        dec_9_cap = decide_request(
            req_9a, active_8 + [req_9a], full_workers, capacity_limit=48, memory=mem_128,
            io_state=healthy, dedicated=False, platform_name="linux", now=60.0,
        )
        self.assertEqual(dec_9_cap["admission_state"], "blocked")
        self.assertEqual(dec_9_cap["first_blocker"]["kind"], "capacity")

        capturing = [{
            "ticket": "r-cap", "batch": active_8[0]["ticket"], "name": "Source capture",
            "state": "running", "workers": 1, "locks": ["snapshot"], "shared_locks": [],
            "memory_mib": 2048, "order": 1,
        }]
        dec_9_snap = decide_request(
            req_9a, active_8 + [req_9a], capturing, capacity_limit=48, memory=mem_128,
            io_state=healthy, dedicated=False, platform_name="linux", now=60.0,
        )
        self.assertEqual(dec_9_snap["admission_state"], "blocked")
        self.assertEqual(dec_9_snap["first_blocker"]["kind"], "capture_lock")

    def test_under_io_pressure_throttles_cold_builds_and_captures_but_allows_light_and_warm(self):
        mem_64 = _mem(64, 60)
        pressured = _eval_samples(
            [{"at": 10.0, "avg60": 14.0}], now=10.0, platform_name="linux",
        )
        self.assertTrue(pressured["io_pressured"])

        # Cold build classification: missing cache or unobserved folder -> cold; warm folder + cache -> warm.
        warm_cache_dir = self.root / "warm-go-cache"
        warm_cache_dir.mkdir()
        (warm_cache_dir / "entry").write_text("ok", encoding="utf-8")
        go_cache_path = str(warm_cache_dir.resolve())
        go_op = {"ticket": "q-go", "name": "test:digest", "state": "queued", "workers": 2,
                 "locks": ["go"], "shared_locks": ["go"], "build_cache_paths": [go_cache_path], "order": 2}
        self.assertTrue(io_pressure.is_cold_build(go_op, warm_builds=set(), cache_present=True))
        keys = io_pressure.build_keys_for(go_op)
        self.assertEqual(keys, (go_cache_path,))
        io_pressure.record_warm_builds(self.queue, go_op)
        warm_keys = io_pressure.read_warm_builds(self.queue)
        self.assertIn(keys[0], warm_keys)
        self.assertFalse(io_pressure.is_cold_build(go_op, warm_builds=warm_keys, cache_present=True))
        self.assertTrue(io_pressure.is_cold_build(go_op, warm_builds=warm_keys, cache_present=False))

        # Running cold build blocks a second cold build and a new capture under IO pressure.
        running_cold = [{
            "ticket": "r-cold", "name": "test:digest", "state": "running", "workers": 2,
            "locks": ["go"], "shared_locks": ["go"], "build_cache_paths": [go_cache_path],
            "memory_mib": 4096, "order": 1,
        }]
        second_cold = {
            "ticket": "q-cold2", "name": "lint:full", "state": "queued", "workers": 2,
            "locks": ["lint"], "shared_locks": [], "build_cache_paths": [go_cache_path], "order": 2,
        }
        blocked_cold = decide_operation(
            second_cold, running_cold, capacity_limit=12, memory=mem_64,
            io_state=pressured, warm_builds=set(), dedicated=False, platform_name="linux", now=10.0,
        )
        self.assertEqual(blocked_cold["admission_state"], "blocked")
        self.assertEqual(blocked_cold["first_blocker"]["kind"], "io_pressure")
        self.assertEqual(blocked_cold["first_blocker"]["blocking_ticket"], "r-cold")

        # Capture is also throttled while a cold build is running under IO pressure.
        req_light = _request_entry(3)
        self.assertFalse(can_start_capture(
            [req_light], running_cold, capacity_limit=12, memory=mem_64,
            io_state=pressured, warm_builds=set(), dedicated=False, platform_name="linux", now=10.0,
        ))

        # Unrelated eligible light stage AND warm build still start under IO pressure.
        light_stage = {
            "ticket": "q-light", "name": "comments:check", "state": "queued", "workers": 1,
            "locks": ["docs"], "shared_locks": ["docs"], "order": 3,
        }
        admitted_light = decide_operation(
            light_stage, running_cold, capacity_limit=12, memory=mem_64,
            io_state=pressured, warm_builds=set(), dedicated=False, platform_name="linux", now=10.0,
        )
        self.assertEqual(admitted_light["admission_state"], "admissible")

        running_cap = [{
            "ticket": "r-cap", "name": "Source capture", "state": "running", "workers": 1,
            "locks": ["snapshot"], "shared_locks": [], "memory_mib": 2048, "order": 1,
        }]
        warm_stage = {
            "ticket": "q-warm", "name": "test:digest", "state": "queued", "workers": 2,
            "locks": ["go"], "shared_locks": ["go"], "build_cache_paths": [go_cache_path], "order": 4,
        }
        admitted_warm = decide_operation(
            warm_stage, running_cap, capacity_limit=12, memory=mem_64,
            io_state=pressured, warm_builds=warm_keys, dedicated=False, platform_name="linux", now=10.0,
        )
        self.assertEqual(admitted_warm["admission_state"], "admissible")

        # Once the running cold build finishes and leaves the running set, waiting cold work starts.
        unblocked = decide_operation(
            second_cold, [], capacity_limit=12, memory=mem_64,
            io_state=pressured, dedicated=False, platform_name="linux", now=10.0,
        )
        self.assertEqual(unblocked["admission_state"], "admissible")

    def test_queue_replay_48_slot_expansion_and_sustained_pressure(self):
        import io
        import os
        from verification_lifecycle import queue_trace

        # Record a real trace through queue_trace.record() on a 48-slot Linux host.
        def _record_trace(name, io_avg60_values, *, dedicated=False):
            qdir = self.root / f"rec-{name}"
            qdir.mkdir()
            for i in range(1, 9):
                (qdir / f"{i:020d}-req.lease").write_text(json.dumps({
                    "ticket": f"{i:020d}-req", "kind": "request", "state": "sharing",
                    "name": f"check-{i}", "queued_at": 0.0, "workers": 1,
                    "admissions": [{"name": f"check-{i}", "locks": [f"l{i}"], "shared_locks": [], "workers": 1}],
                    "plan": {"names": [f"check-{i}"], "stages": [{"name": f"check-{i}", "kind": "task"}]},
                }), encoding="utf-8")
                (qdir / f"{i:020d}-batch.lease").write_text(json.dumps({
                    "ticket": f"{i:020d}-batch", "kind": "batch", "state": "running", "phase": "execution",
                    "name": "verification batch", "members": [f"{i:020d}-req"], "queued_at": 0.0,
                    "started_at": 0.0, "workers": 1,
                }), encoding="utf-8")
                (qdir / f"{i:020d}-stage.resource").write_text(json.dumps({
                    "ticket": f"{i:020d}-stage", "batch": f"{i:020d}-batch", "name": f"check-{i}",
                    "state": "running", "workers": 1, "locks": [f"l{i}"], "shared_locks": [],
                    "order": i, "started_at": 0.0, "memory_mib": 2048, "memory_source": "worker_default",
                }), encoding="utf-8")

            step_times = [0.0, 15.0, 30.0, 45.0, 60.0, 61.0, 80.0, 100.0]
            step_io = [*io_avg60_values, io_avg60_values[-1], io_avg60_values[-1], io_avg60_values[-1]]
            idx = {"n": 0}

            def _apply_step(step):
                at = step_times[step]
                if at == 60.0:
                    (qdir / "00000000000000000009-req.lease").write_text(json.dumps({
                        "ticket": "00000000000000000009-req", "kind": "request", "state": "queued",
                        "name": "comments:check", "queued_at": 60.0, "workers": 1,
                        "admissions": [{"name": "comments:check", "locks": ["docs"], "shared_locks": ["docs"], "workers": 1}],
                        "plan": {"names": ["comments:check"], "stages": [{"name": "comments:check", "kind": "task"}]},
                    }), encoding="utf-8")
                    (qdir / "00000000000000000009-batch.lease").write_text(json.dumps({
                        "ticket": "00000000000000000009-batch", "kind": "batch", "state": "running", "phase": "capture",
                        "name": "verification batch", "members": ["00000000000000000009-req"],
                        "queued_at": 60.0, "started_at": 60.0, "workers": 1,
                    }), encoding="utf-8")
                elif at == 61.0:
                    (qdir / "00000000000000000009-batch.lease").write_text(json.dumps({
                        "ticket": "00000000000000000009-batch", "kind": "batch", "state": "running", "phase": "execution",
                        "name": "verification batch", "members": ["00000000000000000009-req"],
                        "queued_at": 60.0, "started_at": 60.0, "workers": 1,
                    }), encoding="utf-8")
                    (qdir / "s9-stage.resource").write_text(json.dumps({
                        "ticket": "s9-stage", "batch": "00000000000000000009-batch",
                        "name": "comments:check", "state": "running", "workers": 1,
                        "locks": ["docs"], "shared_locks": ["docs"], "order": int(61.0 * 1e9), "started_at": 61.0,
                        "memory_mib": 2048, "memory_source": "worker_default",
                    }), encoding="utf-8")
                elif at == 80.0:
                    (qdir / "00000000000000000001-stage.resource").unlink()
                    (qdir / "00000000000000000001-batch.lease").unlink()
                elif at == 100.0:
                    (qdir / "s9-stage.resource").unlink()
                    (qdir / "00000000000000000009-batch.lease").unlink()

            mono_calls = {"n": 0}

            def _fake_monotonic():
                c = mono_calls["n"]
                mono_calls["n"] += 1
                if c == 0:
                    return 0.0
                return step_times[min(c - 1, len(step_times) - 1)]

            def _fake_time():
                return step_times[min(idx["n"], len(step_times) - 1)]

            def _fake_io():
                return step_io[min(idx["n"], len(step_io) - 1)]

            def _fake_sleep(_dt):
                idx["n"] += 1
                if idx["n"] < len(step_times):
                    _apply_step(idx["n"])

            buf = io.StringIO()
            with patch.dict(os.environ, {"PW_TEST_EXECUTION_ROOT": str(qdir)}), \
                    patch.object(queue_trace, "capacity", return_value=48), \
                    patch.object(queue_trace, "dedicated_host", return_value=dedicated), \
                    patch.object(queue_trace, "host_memory_mib",
                                 return_value={"total_mib": 128 * MIB_PER_GIB, "available_mib": 110 * MIB_PER_GIB}), \
                    patch.object(queue_trace, "read_io_some_avg60", side_effect=_fake_io), \
                    patch.object(queue_trace.sys, "platform", "linux"), \
                    patch.object(queue_trace.time, "monotonic", side_effect=_fake_monotonic), \
                    patch.object(queue_trace.time, "time", side_effect=_fake_time), \
                    patch.object(queue_trace.time, "sleep", side_effect=_fake_sleep), \
                    patch("sys.stdout", buf):
                queue_trace.record(100.0)
            lines = buf.getvalue().splitlines()
            header = json.loads(lines[0])
            self.assertEqual(header["platform"], "linux")
            self.assertEqual(header["dedicated"], dedicated)
            return lines

        healthy_lines = _record_trace("g-healthy", [1.0, 1.0, 1.0, 1.0, 1.0], dedicated=False)
        healthy_rows = replay(healthy_lines)
        # With healthy IO on 48 slots (ceiling 16), batch 9 starts immediately at t=60 (stage at t=61, wait=1s).
        self.assertAlmostEqual(healthy_rows["00000000000000000009-req"]["wait"], 1.0, places=3)
        self.assertIsNone(healthy_rows["00000000000000000009-req"]["first_blocker"])

        pressured_lines = _record_trace("g-pressured", [12.0, 12.0, 12.0, 12.0, 12.0], dedicated=False)
        pressured_rows = replay(pressured_lines)
        # Under sustained >=10% IO pressure, ceiling stays 8; batch 9 waits until batch 1 ends at t=80 (+1s capture = 21s).
        self.assertGreaterEqual(pressured_rows["00000000000000000009-req"]["wait"], 20.0)
        self.assertEqual(pressured_rows["00000000000000000009-req"]["first_blocker"]["kind"], "batch_limit")

        dedicated_lines = _record_trace("g-dedicated", [1.0, 1.0, 1.0, 1.0, 1.0], dedicated=True)
        dedicated_rows = replay(dedicated_lines)
        # On a dedicated host, ceiling stays 8 even with healthy IO samples.
        self.assertGreaterEqual(dedicated_rows["00000000000000000009-req"]["wait"], 20.0)
        self.assertEqual(dedicated_rows["00000000000000000009-req"]["first_blocker"]["kind"], "batch_limit")

        # Record -> replay starting in the middle of a healthy minute (healthy_since=0.0, recording starts at t=45.0):
        # replay reads the recorded state (not its own empty history) so at t=60.0 the healthy minute completes -> ceiling 16!
        qdir_mid = self.root / "rec-mid-healthy"
        qdir_mid.mkdir()
        q_mid = execution.Queue(qdir_mid, self.root / "h-mid-healthy")
        for i in range(1, 9):
            (qdir_mid / f"{i:020d}-req.lease").write_text(json.dumps({
                "ticket": f"{i:020d}-req", "kind": "request", "state": "sharing",
                "name": f"check-{i}", "queued_at": 0.0, "workers": 1,
                "admissions": [{"name": f"check-{i}", "locks": [f"l{i}"], "shared_locks": [], "workers": 1}],
                "plan": {"names": [f"check-{i}"], "stages": [{"name": f"check-{i}", "kind": "task"}]},
            }), encoding="utf-8")
            (qdir_mid / f"{i:020d}-batch.lease").write_text(json.dumps({
                "ticket": f"{i:020d}-batch", "kind": "batch", "state": "running", "phase": "execution",
                "name": "verification batch", "members": [f"{i:020d}-req"], "queued_at": 0.0,
                "started_at": 0.0, "workers": 1,
            }), encoding="utf-8")
            (qdir_mid / f"{i:020d}-stage.resource").write_text(json.dumps({
                "ticket": f"{i:020d}-stage", "batch": f"{i:020d}-batch", "name": f"check-{i}",
                "state": "running", "workers": 1, "locks": [f"l{i}"], "shared_locks": [],
                "order": i, "started_at": 0.0, "memory_mib": 2048, "memory_source": "worker_default",
            }), encoding="utf-8")
        # Queue already observed 30s of healthy <5% IO before recording begins at t=45.0.
        for pre_at in (0.0, 15.0, 30.0):
            with q_mid.locked():
                io_pressure.record_io_sample(q_mid, now=pre_at, avg60=1.5, platform_name="linux", dedicated=False)
        with q_mid.locked():
            io_pressure.record_io_sample(q_mid, now=45.0, avg60=1.5, platform_name="linux", dedicated=False)

        mid_times = [45.0, 60.0, 61.0, 80.0, 100.0]
        mid_idx = {"n": 0}
        mid_mono = {"n": 0}

        def _mid_mono():
            c = mid_mono["n"]
            mid_mono["n"] += 1
            if c == 0:
                return 45.0
            return mid_times[min(c - 1, len(mid_times) - 1)]

        def _mid_time():
            return mid_times[min(mid_idx["n"], len(mid_times) - 1)]

        def _mid_sleep(_dt):
            mid_idx["n"] += 1
            if mid_idx["n"] >= len(mid_times):
                return
            at = mid_times[mid_idx["n"]]
            if at == 60.0:
                with q_mid.locked():
                    io_pressure.record_io_sample(q_mid, now=60.0, avg60=1.5, platform_name="linux", dedicated=False)
                (qdir_mid / "00000000000000000009-req.lease").write_text(json.dumps({
                    "ticket": "00000000000000000009-req", "kind": "request", "state": "queued",
                    "name": "comments:check", "queued_at": 60.0, "workers": 1,
                    "admissions": [{"name": "comments:check", "locks": ["docs"], "shared_locks": ["docs"], "workers": 1}],
                    "plan": {"names": ["comments:check"], "stages": [{"name": "comments:check", "kind": "task"}]},
                }), encoding="utf-8")
                (qdir_mid / "00000000000000000009-batch.lease").write_text(json.dumps({
                    "ticket": "00000000000000000009-batch", "kind": "batch", "state": "running", "phase": "capture",
                    "name": "verification batch", "members": ["00000000000000000009-req"],
                    "queued_at": 60.0, "started_at": 60.0, "workers": 1,
                }), encoding="utf-8")
            elif at == 61.0:
                (qdir_mid / "00000000000000000009-batch.lease").write_text(json.dumps({
                    "ticket": "00000000000000000009-batch", "kind": "batch", "state": "running", "phase": "execution",
                    "name": "verification batch", "members": ["00000000000000000009-req"],
                    "queued_at": 60.0, "started_at": 60.0, "workers": 1,
                }), encoding="utf-8")
                (qdir_mid / "s9-stage.resource").write_text(json.dumps({
                    "ticket": "s9-stage", "batch": "00000000000000000009-batch",
                    "name": "comments:check", "state": "running", "workers": 1,
                    "locks": ["docs"], "shared_locks": ["docs"], "order": int(61.0 * 1e9), "started_at": 61.0,
                    "memory_mib": 2048, "memory_source": "worker_default",
                }), encoding="utf-8")
            elif at == 80.0:
                (qdir_mid / "00000000000000000001-stage.resource").unlink()
                (qdir_mid / "00000000000000000001-batch.lease").unlink()
            elif at == 100.0:
                (qdir_mid / "s9-stage.resource").unlink()
                (qdir_mid / "00000000000000000009-batch.lease").unlink()

        buf_mid = io.StringIO()
        with patch.dict(os.environ, {"PW_TEST_EXECUTION_ROOT": str(qdir_mid)}), \
                patch.object(queue_trace, "capacity", return_value=48), \
                patch.object(queue_trace, "dedicated_host", return_value=False), \
                patch.object(queue_trace, "host_memory_mib",
                             return_value={"total_mib": 128 * MIB_PER_GIB, "available_mib": 110 * MIB_PER_GIB}), \
                patch.object(queue_trace.sys, "platform", "linux"), \
                patch.object(queue_trace.time, "monotonic", side_effect=_mid_mono), \
                patch.object(queue_trace.time, "time", side_effect=_mid_time), \
                patch.object(queue_trace.time, "sleep", side_effect=_mid_sleep), \
                patch("sys.stdout", buf_mid):
            queue_trace.record(55.0)
        mid_lines = buf_mid.getvalue().splitlines()
        mid_header = json.loads(mid_lines[0])
        self.assertEqual(mid_header["io_pressure_state"]["healthy_since"], 0.0)
        mid_rows = replay(mid_lines)
        self.assertAlmostEqual(mid_rows["00000000000000000009-req"]["wait"], 1.0, places=3)
        self.assertIsNone(mid_rows["00000000000000000009-req"]["first_blocker"])

    def test_stored_io_state_property_matches_unbounded_history_without_sample_list(self):
        import random

        rng = random.Random(20261226)
        # Include an explicit >400s pressure-then-hysteresis sequence that would have failed under a 300s list.
        explicit_seq = [(0.0, 12.0)] + [(10.0 * k, 7.0) for k in range(1, 45)]
        sequences = [explicit_seq]
        for _ in range(12):
            t = 0.0
            seq = []
            for _ in range(40):
                t += rng.choice([5.0, 10.0, 15.0, 20.0])
                val = rng.choice([None, 1.0, 4.9, 5.0, 7.5, 9.9, 10.0, 15.0])
                seq.append((t, val))
            sequences.append(seq)

        for seq_idx, seq in enumerate(sequences):
            q = execution.Queue(self.root / f"prop-q-{seq_idx}", self.root / f"prop-h-{seq_idx}")
            history_so_far = []
            for at, val in seq:
                history_so_far.append({"at": at, "avg60": val})
                with q.locked():
                    step_state = io_pressure.record_io_sample(
                        q, now=at, avg60=val, platform_name="linux", dedicated=False,
                    )
                oracle_state = _eval_samples(
                    history_so_far, now=at, platform_name="linux", dedicated=False,
                )
                self.assertEqual(step_state, oracle_state)
            # Persisted file holds only the state fields, never a sample list.
            stored_file = json.loads(io_pressure.io_pressure_path(q).read_text(encoding="utf-8"))
            self.assertNotIn("samples", stored_file)
            if seq_idx == 0:
                self.assertTrue(step_state["io_pressured"])
                self.assertFalse(step_state["expansion_allowed"])

    def test_real_plan_build_cache_throttles_build_cross_and_rust_but_not_gocache_trim(self):
        import os
        from verification_plan import catalog, expand
        from verification_resources import allocated_resources, demand, stage_profile

        data = catalog()
        mem_64 = _mem(64, 60)
        pressured = _eval_samples(
            [{"at": 10.0, "avg60": 14.0}], now=10.0, platform_name="linux",
        )
        from artifact_paths import compiler_cache_path
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}):
            # Running cold build derived from the real plan ("build").
            build_stage = expand(["build"])[0]
            build_spec = stage_profile(self.queue, build_stage, data, 12, {})
            running_build = {
                **allocated_resources(build_spec, workers=demand(build_spec, 12)),
                "ticket": "r-build", "name": "build", "state": "running", "order": 1,
                "memory_mib": 4096,
            }
            self.assertEqual(running_build["build_cache_paths"], [str(compiler_cache_path("go"))])
            self.assertNotIn("build_caches", running_build)

            # Real-plan build:cross (["go"]), den:test:rust (["den"]), and codegen:den-types:check (["go"])
            # must all be throttled as cold builds under IO pressure.
            for name, expected_caches in (
                ("build:cross", ["go"]),
                ("den:test:rust", ["den"]),
                ("codegen:den-types:check", ["go"]),
            ):
                with self.subTest(stage=name):
                    stage = expand([name])[0]
                    spec = stage_profile(self.queue, stage, data, 12, {})
                    cand = {
                        **allocated_resources(spec, workers=demand(spec, 12)),
                        "ticket": f"q-{name}", "name": name, "state": "queued", "order": 2,
                    }
                    self.assertEqual(
                        cand["build_cache_paths"],
                        [str(compiler_cache_path(c)) for c in expected_caches],
                    )
                    self.assertNotIn("build_caches", cand)
                    self.assertTrue(io_pressure.is_build_operation(cand))
                    dec = decide_operation(
                        cand, [running_build], capacity_limit=12, memory=mem_64,
                        io_state=pressured, warm_builds=set(), dedicated=False, platform_name="linux", now=10.0,
                    )
                    self.assertEqual(dec["admission_state"], "blocked")
                    self.assertEqual(dec["first_blocker"]["kind"], "io_pressure")

            # Real-plan gocache:trim holds the lint lock but declares no build_caches, so it is NOT a build.
            trim_stage = {"kind": "task", "name": "gocache:trim", "arguments": ["gocache:trim"]}
            trim_spec = stage_profile(self.queue, trim_stage, data, 12, {})
            trim_cand = {
                **allocated_resources(trim_spec, workers=demand(trim_spec, 12)),
                "ticket": "q-trim", "name": "gocache:trim", "state": "queued", "order": 3,
            }
            self.assertNotIn("build_cache_paths", trim_cand)
            self.assertFalse(io_pressure.is_build_operation(trim_cand))
            trim_dec = decide_operation(
                trim_cand, [running_build], capacity_limit=12, memory=mem_64,
                io_state=pressured, warm_builds=set(), dedicated=False, platform_name="linux", now=10.0,
            )
            self.assertEqual(trim_dec["admission_state"], "admissible")

    def test_combine_preserves_build_caches_and_rejects_unknown_fields(self):
        import os
        from verification_plan import catalog
        from verification_resources import allocated_resources, combine, demand

        data = catalog()
        mem_64 = _mem(64, 60)
        pressured = _eval_samples([{"at": 10.0, "avg60": 14.0}], now=10.0, platform_name="linux")

        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}):
            # build:document-core called by itself via combine() retains build_caches and waits beside a capture under pressure.
            doc_spec = combine([data["resources"]["build:document-core"]])
            self.assertEqual(doc_spec["build_caches"], ["document-core"])
            doc_cand = {
                **allocated_resources(doc_spec, workers=demand(doc_spec, 12)),
                "ticket": "q-doc", "name": "build:document-core", "state": "queued", "order": 2,
            }
            running_capture = [{
                "ticket": "r-cap", "name": "Source capture", "state": "running",
                "workers": 1, "locks": ["snapshot"], "shared_locks": [], "memory_mib": 2048, "order": 1,
            }]
            dec = decide_operation(
                doc_cand, running_capture, capacity_limit=12, memory=mem_64,
                io_state=pressured, warm_builds=set(), dedicated=False, platform_name="linux", now=10.0,
            )
            self.assertEqual(dec["admission_state"], "blocked")
            self.assertEqual(dec["first_blocker"]["kind"], "io_pressure")

            # Combined call with one warm part (go) and one cold part (document-core) counts as cold.
            combined_spec = combine([data["resources"]["build"], data["resources"]["build:document-core"]])
            self.assertEqual(combined_spec["build_caches"], ["document-core", "go"])
            comb_go = self.root / "comb-go"
            comb_cc = self.root / "comb-cc"
            comb_go.mkdir()
            (comb_cc / "document-core").mkdir(parents=True)
            comb_env = {"GOCACHE": str(comb_go), "PW_COMPILER_CACHE_DIR": str(comb_cc)}
            combined_entry = allocated_resources(combined_spec, workers=demand(combined_spec, 12), environment=comb_env)
            go_path = str(comb_go.resolve())
            self.assertTrue(io_pressure.is_cold_build(
                combined_entry, warm_builds={go_path}, cache_present=True,
            ))
            # Recording warm builds for the combined entry records every resolved folder so both become warm.
            io_pressure.record_warm_builds(self.queue, combined_entry)
            warm = io_pressure.read_warm_builds(self.queue)
            self.assertFalse(io_pressure.is_cold_build(combined_entry, warm_builds=warm, cache_present=True))

            # Unknown field on a resource profile fails explicitly instead of being silently dropped.
            with self.assertRaises(ValueError):
                combine([{"locks": ["go"], "workers": 1, "unhandled_field": True}])

    def test_decide_test_warm_without_cargo_target_dir_and_cold_when_cleared_with_foreign_var(self):
        import os
        import shutil
        from artifact_paths import compiler_cache_path
        from verification_plan import catalog
        from verification_resources import allocated_resources

        data = catalog()
        decide_spec = dict(data["resources"]["decide:test"], name="decide:test")
        self.assertEqual(decide_spec["build_caches"], ["decide"])

        cache_root = self.root / "compiler-cache"
        decide_dir = cache_root / "decide"
        decide_dir.mkdir(parents=True)
        (decide_dir / "sentinel").write_text("ok", encoding="utf-8")

        env_no_cargo = {"PW_COMPILER_CACHE_DIR": str(cache_root)}
        self.assertEqual(compiler_cache_path("decide", environment=env_no_cargo), decide_dir.resolve())
        decide_entry = allocated_resources(decide_spec, workers=1, environment=env_no_cargo)
        self.assertEqual(decide_entry["build_cache_paths"], [str(decide_dir.resolve())])
        io_pressure.record_warm_builds(self.queue, decide_entry)
        warm = io_pressure.read_warm_builds(self.queue)
        # After a successful run, decide:test is NOT cold even without CARGO_TARGET_DIR set.
        self.assertFalse(io_pressure.is_cold_build(decide_entry, warm_builds=warm))

        # After clearing its decide folder, it IS cold even when a foreign CARGO_TARGET_DIR is populated.
        shutil.rmtree(decide_dir)
        foreign = self.root / "foreign-cargo-target"
        foreign.mkdir()
        (foreign / "artifact").write_text("foreign", encoding="utf-8")
        env_foreign = {"PW_COMPILER_CACHE_DIR": str(cache_root), "CARGO_TARGET_DIR": str(foreign)}
        decide_foreign_entry = allocated_resources(decide_spec, workers=1, environment=env_foreign)
        self.assertEqual(decide_foreign_entry["build_cache_paths"], [str(decide_dir.resolve())])
        self.assertTrue(io_pressure.is_cold_build(decide_foreign_entry, warm_builds=warm))

    def test_launcher_cache_folders_match_artifact_paths_for_every_cache_name(self):
        import os
        import subprocess
        from artifact_paths import COMPILER_CACHES, compiler_cache_path
        gen_dir_path = str(SCRIPTS / "generation")
        added_gen_path = gen_dir_path not in sys.path
        if added_gen_path:
            sys.path.insert(0, gen_dir_path)
        try:
            import runtime as gen_runtime
        finally:
            if added_gen_path and gen_dir_path in sys.path:
                sys.path.remove(gen_dir_path)

        repo_root = SCRIPTS.parent
        cache_root = self.root / "launcher-cache"
        go_cache = self.root / "go-cache"
        foreign_cargo = self.root / "foreign-target"
        base_env = {
            "PATH": os.environ.get("PATH", ""),
            "HOME": str(self.root),
            "PW_COMPILER_CACHE_DIR": str(cache_root),
            "GOCACHE": str(go_cache),
            "CARGO_TARGET_DIR": str(foreign_cargo),
        }

        def _cli_path(cache_name, env):
            out = subprocess.check_output(
                [sys.executable, str(SCRIPTS / "artifact_paths.py"), "compiler-cache", cache_name, str(repo_root)],
                env=env, text=True,
            ).strip()
            return Path(out).resolve()

        # Verify every named cache via CLI matches compiler_cache_path().
        for name in sorted(COMPILER_CACHES):
            self.assertEqual(_cli_path(name, base_env), compiler_cache_path(name, repo_root, environment=base_env))

        # 1. decide-environment.sh -> decide
        decide_out = subprocess.check_output(
            ["bash", "-c", f'ROOT="{repo_root}"; source "{SCRIPTS}/toolchain/decide-environment.sh"; printf %s "$CARGO_TARGET_DIR"'],
            env=base_env, text=True,
        ).strip()
        self.assertEqual(Path(decide_out).resolve(), _cli_path("decide", base_env))

        # 2. build-document-core.sh -> document-core
        doc_line = (SCRIPTS / "build-document-core.sh").read_text(encoding="utf-8")
        self.assertIn('artifact_paths.py" compiler-cache document-core', doc_line)
        self.assertEqual(_cli_path("document-core", base_env), (cache_root / "document-core").resolve())

        # 3. generation/runtime.py -> generation-rust
        with patch.dict(os.environ, base_env, clear=False):
            _, gen_dir = gen_runtime.paths("native")
        self.assertEqual(gen_dir.resolve(), _cli_path("generation-rust", base_env))

        # 4. den: non-CI uses compiler-cache/den; GITHUB_ACTIONS=true honors CARGO_TARGET_DIR (or repo/lycaon-den/target).
        snap_text = (SCRIPTS / "test-source-snapshot.sh").read_text(encoding="utf-8")
        self.assertIn('artifact_paths.py" compiler-cache den', snap_text)
        self.assertEqual(_cli_path("den", base_env), (cache_root / "den").resolve())
        ci_env = {**base_env, "GITHUB_ACTIONS": "true"}
        self.assertEqual(_cli_path("den", ci_env), foreign_cargo.resolve())
        ci_default_env = {k: v for k, v in ci_env.items() if k != "CARGO_TARGET_DIR"}
        self.assertEqual(_cli_path("den", ci_default_env), (repo_root / "lycaon-den" / "target").resolve())

        # 5. go: GOCACHE
        self.assertEqual(_cli_path("go", base_env), go_cache.resolve())

    def test_every_real_plan_build_caches_form_round_trips_through_request_admission_trace_and_replay(self):
        import os
        from verification_lifecycle import queue_trace
        from verification_lifecycle.admission import normalize_admission
        from verification_plan import catalog, expand

        data = catalog()
        # Representative real-plan stages covering every build_caches shape: none, 1-element list, multi-element list.
        cases = (
            ("comments:check", None),
            ("build", ["go"]),
            ("den:test:rust", ["den"]),
            ("build:lycaon-dev", ["decide", "document-core", "generation-rust", "go"]),
        )
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared"}):
            for idx, (stage_name, expected) in enumerate(cases, start=1):
                with self.subTest(stage=stage_name):
                    if stage_name in data["tasks"]:
                        stages = expand([stage_name])
                    else:
                        stages = [{"kind": "task", "name": stage_name, "arguments": [stage_name]}]
                    plan = {"names": [stage_name], "stages": stages}
                    adms = batch.request_admissions(self.queue, plan, 12, {})
                    self.assertEqual(len(adms), 1)
                    self.assertNotIn("cold_build", adms[0])
                    self.assertNotIn("build_caches", adms[0])
                    expected_paths = (
                        io_pressure.resolve_build_cache_paths(expected, environment={})
                        if expected is not None else None
                    )
                    self.assertEqual(adms[0].get("build_cache_paths"), expected_paths)
                    norm = normalize_admission(adms[0])
                    self.assertEqual(norm.get("build_cache_paths"), expected_paths)

                    req_entry = {
                        "ticket": f"{idx:020d}-req", "kind": "request", "state": "queued",
                        "name": stage_name, "queued_at": 1.0, "workers": norm["workers"],
                        "admissions": [adms[0]], "plan": plan,
                    }
                    batch_entry = {
                        "ticket": f"{idx:020d}-batch", "kind": "batch", "state": "running",
                        "phase": "execution", "name": "verification batch",
                        "members": [req_entry["ticket"]], "queued_at": 1.0, "started_at": 1.0,
                        "workers": norm["workers"],
                    }
                    stage_entry = {
                        "ticket": f"{idx:020d}-stage", "batch": batch_entry["ticket"],
                        "name": stage_name, "state": "running", "workers": norm["workers"],
                        "locks": norm["locks"], "shared_locks": norm["shared_locks"],
                        "order": idx, "started_at": 2.0, "memory_mib": norm["memory_mib"],
                        "memory_source": norm["memory_source"],
                        **({"build_cache_paths": list(expected_paths)} if expected_paths is not None else {}),
                    }
                    projected_req = queue_trace.project(req_entry, record_cold=True)
                    projected_stage = queue_trace.project(stage_entry, record_cold=True)
                    self.assertEqual(projected_req["admissions"][0].get("build_cache_paths"), expected_paths)
                    self.assertEqual(projected_stage.get("build_cache_paths"), expected_paths)
                    lines = [
                        json.dumps({"version": 1, "capacity": 12, "batch_limit": 8,
                                    "platform": "linux", "dedicated": False,
                                    "memory_total_mib": 64 * MIB_PER_GIB}),
                        json.dumps({"at": 1.0, "monotonic_delta": 0.0, "changes": {
                            f"{req_entry['ticket']}.lease": projected_req,
                        }}),
                        json.dumps({"at": 2.0, "monotonic_delta": 1.0, "changes": {
                            f"{batch_entry['ticket']}.lease": queue_trace.project(batch_entry),
                            f"{stage_entry['ticket']}.resource": projected_stage,
                        }}),
                        json.dumps({"at": 5.0, "monotonic_delta": 4.0, "changes": {
                            f"{stage_entry['ticket']}.resource": None,
                            f"{batch_entry['ticket']}.lease": None,
                            f"{req_entry['ticket']}.lease": None,
                        }}),
                    ]
                    _, _, _, events, _ = queue_trace.read_trace_full(lines)
                    reloaded_req = events[f"{req_entry['ticket']}.lease"][0][1]
                    reloaded_stage = events[f"{stage_entry['ticket']}.resource"][0][1]
                    self.assertEqual(reloaded_req["admissions"][0].get("build_cache_paths"), expected_paths)
                    self.assertEqual(reloaded_stage.get("build_cache_paths"), expected_paths)
                    rows = replay(lines)
                    self.assertIn(req_entry["ticket"], rows)

    def test_cold_build_computed_at_decision_time_when_cache_changes_between_request_and_admission(self):
        import os
        import shutil
        from verification_plan import expand

        mem_64 = _mem(64, 60)
        pressured = _eval_samples([{"at": 10.0, "avg60": 14.0}], now=10.0, platform_name="linux")
        go_cache = self.root / "dynamic-gocache"
        go_cache.mkdir()
        (go_cache / "obj").write_text("warm", encoding="utf-8")
        go_cache_str = str(go_cache.resolve())
        plan = {"names": ["build"], "stages": expand(["build"])}

        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared",
                                     "GOCACHE": go_cache_str}):
            from verification_lifecycle.admission import admission_block
            # Case 1: warm when request is created, then cache cleared before admission/start -> BOTH say cold (blocked).
            io_pressure.record_warm_builds(self.queue, {"build_cache_paths": [go_cache_str]})
            warm_before = io_pressure.read_warm_builds(self.queue)
            adms = batch.request_admissions(self.queue, plan, 12, os.environ)
            self.assertNotIn("cold_build", adms[0])
            req_entry = {
                "ticket": "00000000000000000010-req", "kind": "request", "state": "queued",
                "name": "build", "compatibility": "c-build", "queued_at": 10.0, "order": 10,
                "workers": adms[0]["workers"], "admissions": adms, "admission": adms[0], "plan": plan,
            }
            stage_cand = {**adms[0], "ticket": "q-build", "state": "queued", "order": 10}
            running_cold_rust = [{
                "ticket": "r-rust", "name": "build:decide", "state": "running", "workers": 1,
                "locks": ["rust"], "shared_locks": [],
                "build_cache_paths": [str((self.root / "cold-decide").resolve())],
                "memory_mib": 2048, "order": 1,
            }]
            # Clear the cache after request creation.
            shutil.rmtree(go_cache)
            req_block_cold = admission_block(
                req_entry, running_cold_rust, capacity_limit=12,
                mem_ctx={"enforced": False}, io_state=pressured, warm_builds=warm_before, now=10.0,
            )
            op_dec_cold = decide_operation(
                stage_cand, running_cold_rust, capacity_limit=12, memory=mem_64,
                io_state=pressured, warm_builds=warm_before, dedicated=False, platform_name="linux", now=10.0,
            )
            self.assertEqual(req_block_cold["kind"], "io_pressure")
            self.assertEqual(op_dec_cold["admission_state"], "blocked")
            self.assertEqual(op_dec_cold["first_blocker"]["kind"], "io_pressure")

            # Case 2: cold when request is created, then cache populated + warmed before admission -> BOTH say warm (admissible).
            q2 = execution.Queue(self.root / "q-warm-later", self.root / "h-warm-later")
            adms2 = batch.request_admissions(q2, plan, 12, os.environ)
            self.assertNotIn("cold_build", adms2[0])
            go_cache.mkdir()
            (go_cache / "obj").write_text("warmed", encoding="utf-8")
            io_pressure.record_warm_builds(q2, {"build_cache_paths": [go_cache_str]})
            warm_after = io_pressure.read_warm_builds(q2)
            req_entry2 = {**req_entry, "admissions": adms2, "admission": adms2[0]}
            stage_cand2 = {**adms2[0], "ticket": "q-build-2", "state": "queued", "order": 11}
            req_block_warm = admission_block(
                req_entry2, running_cold_rust, capacity_limit=12,
                mem_ctx={"enforced": False}, io_state=pressured, warm_builds=warm_after, now=10.0,
            )
            op_dec_warm = decide_operation(
                stage_cand2, running_cold_rust, capacity_limit=12, memory=mem_64,
                io_state=pressured, warm_builds=warm_after, dedicated=False, platform_name="linux", now=10.0,
            )
            self.assertIsNone(req_block_warm)
            self.assertEqual(op_dec_warm["admission_state"], "admissible")

    def test_backward_clock_jump_breaks_healthy_window_and_treats_negative_age_as_not_fresh(self):
        # Establish an expanded healthy state at t=100.0.
        state = io_pressure.initial_io_state()
        for at in (40.0, 55.0, 70.0, 85.0, 100.0):
            state = io_pressure.advance_io_state(state, at, 1.5)
        self.assertTrue(state["expanded"])
        self.assertFalse(state["pressured"])

        # Reading alone at an earlier clock time (negative age) is NOT fresh and disables expansion.
        neg_view = io_pressure.evaluate_stored_io_state(
            state, now=80.0, platform_name="linux", dedicated=False,
        )
        self.assertFalse(neg_view["fresh"])
        self.assertFalse(neg_view["expansion_allowed"])
        self.assertEqual(neg_view["reason"], "stale_telemetry")

        # Advancing with a backward clock jump (t=50.0 < last_at=100.0) breaks the healthy window
        # and accepts the new sample (high pressure 12.0% is NOT ignored!).
        jumped = io_pressure.advance_io_state(state, 50.0, 12.0)
        self.assertFalse(jumped["expanded"])
        self.assertTrue(jumped["pressured"])
        self.assertEqual(jumped["last_at"], 50.0)
        jumped_view = io_pressure.evaluate_stored_io_state(
            jumped, now=50.0, platform_name="linux", dedicated=False,
        )
        self.assertTrue(jumped_view["fresh"])
        self.assertTrue(jumped_view["io_pressured"])
        self.assertFalse(jumped_view["expansion_allowed"])

    def test_two_checkouts_on_one_queue_resolve_per_checkout_caches_and_share_go_cache(self):
        import os
        from verification_lifecycle import queue_trace
        from verification_plan import expand

        mem_64 = _mem(64, 60)
        pressured = _eval_samples([{"at": 10.0, "avg60": 14.0}], now=10.0, platform_name="linux")
        checkout_a = self.root / "checkout-a"
        checkout_b = self.root / "checkout-b"
        checkout_a.mkdir()
        checkout_b.mkdir()
        go_cache = self.root / "shared-gocache"
        go_cache.mkdir()
        (go_cache / "obj").write_text("ok", encoding="utf-8")
        art_root = self.root / "xdg-cache"
        env_shared = {
            "PW_TEST_CAPACITY": "12",
            "PW_TEST_HOST": "shared",
            "XDG_CACHE_HOME": str(art_root),
            "GOCACHE": str(go_cache),
        }
        den_plan = {"names": ["den:test:rust"], "stages": expand(["den:test:rust"])}
        go_plan = {"names": ["build"], "stages": expand(["build"])}

        with patch.dict(os.environ, env_shared):
            adm_den_a = batch.request_admissions(self.queue, den_plan, 12, env_shared, repo_root=checkout_a)[0]
            adm_den_b = batch.request_admissions(self.queue, den_plan, 12, env_shared, repo_root=checkout_b)[0]
            adm_go_a = batch.request_admissions(self.queue, go_plan, 12, env_shared, repo_root=checkout_a)[0]
            adm_go_b = batch.request_admissions(self.queue, go_plan, 12, env_shared, repo_root=checkout_b)[0]

            # Per-checkout Rust caches resolve to distinct folders; Go's shared cache is identical for both.
            self.assertNotEqual(adm_den_a["build_cache_paths"], adm_den_b["build_cache_paths"])
            self.assertEqual(adm_go_a["build_cache_paths"], adm_go_b["build_cache_paths"])
            self.assertEqual(adm_go_a["build_cache_paths"], [str(go_cache.resolve())])

            # Warm checkout A's den cache and add a legacy non-folder key ("den|linux") which must not warm B.
            den_a_dir = Path(adm_den_a["build_cache_paths"][0])
            den_a_dir.mkdir(parents=True, exist_ok=True)
            (den_a_dir / "crate").write_text("warm", encoding="utf-8")
            io_pressure.record_warm_builds(self.queue, adm_den_a)
            io_pressure.record_warm_build(self.queue, f"den|{sys.platform}")
            io_pressure.record_warm_builds(self.queue, adm_go_a)
            warm = io_pressure.read_warm_builds(self.queue)

            self.assertFalse(io_pressure.is_cold_build(adm_den_a, warm_builds=warm))
            self.assertTrue(io_pressure.is_cold_build(adm_den_b, warm_builds=warm))
            self.assertFalse(io_pressure.is_cold_build(adm_go_a, warm_builds=warm))
            self.assertFalse(io_pressure.is_cold_build(adm_go_b, warm_builds=warm))

            running_den_a = {**adm_den_a, "ticket": "r-den-a", "state": "running", "order": 1,
                             "memory_mib": 2048, "cold_build": False}
            running_den_b = {**adm_den_b, "ticket": "r-den-b", "state": "running", "order": 1,
                             "memory_mib": 2048, "cold_build": True}
            running_cap = {
                "ticket": "r-cap", "name": "Source capture", "state": "running", "workers": 1,
                "locks": ["snapshot"], "shared_locks": [], "memory_mib": 2048, "order": 1,
            }
            cand_cap_a = {
                "ticket": "q-cap-a", "name": "Source capture", "state": "queued", "workers": 1,
                "locks": ["snapshot"], "shared_locks": [], "order": 2,
            }
            cand_cap_b = {**cand_cap_a, "ticket": "q-cap-b"}
            cand_den_a = {**adm_den_a, "ticket": "q-den-a", "state": "queued", "order": 2}
            cand_den_b = {**adm_den_b, "ticket": "q-den-b", "state": "queued", "order": 2}

            # 1. Running cold B blocks A's capture; running warm A allows B's capture.
            dec_cap_a_vs_b = decide_operation(
                cand_cap_a, [running_den_b], capacity_limit=12, memory=mem_64,
                io_state=pressured, warm_builds=warm, dedicated=False, platform_name="linux", now=10.0,
            )
            self.assertEqual(dec_cap_a_vs_b["admission_state"], "blocked")
            self.assertEqual(dec_cap_a_vs_b["first_blocker"]["kind"], "io_pressure")

            dec_cap_b_vs_a = decide_operation(
                cand_cap_b, [running_den_a], capacity_limit=12, memory=mem_64,
                io_state=pressured, warm_builds=warm, dedicated=False, platform_name="linux", now=10.0,
            )
            self.assertEqual(dec_cap_b_vs_a["admission_state"], "admissible")

            # 2. Swapped: beside a running capture, warm A is admissible while cold B is blocked.
            dec_den_a_vs_cap = decide_operation(
                cand_den_a, [running_cap], capacity_limit=12, memory=mem_64,
                io_state=pressured, warm_builds=warm, dedicated=False, platform_name="linux", now=10.0,
            )
            self.assertEqual(dec_den_a_vs_cap["admission_state"], "admissible")

            dec_den_b_vs_cap = decide_operation(
                cand_den_b, [running_cap], capacity_limit=12, memory=mem_64,
                io_state=pressured, warm_builds=warm, dedicated=False, platform_name="linux", now=10.0,
            )
            self.assertEqual(dec_den_b_vs_cap["admission_state"], "blocked")
            self.assertEqual(dec_den_b_vs_cap["first_blocker"]["kind"], "io_pressure")

            # 3. Status and replay agree with admission for both running-cold-B and running-warm-A.
            req_cap_a = {
                "ticket": "00000000000000000002-req-a", "kind": "request", "state": "queued",
                "name": "comments:check", "compatibility": "c-a", "queued_at": 10.0, "order": 2,
                "workers": 1, "admissions": [{"locks": ["docs"], "shared_locks": ["docs"], "workers": 1}],
                "plan": {"names": ["comments:check"], "stages": [{"kind": "task", "name": "comments:check"}]},
            }
            req_cap_b = {**req_cap_a, "ticket": "00000000000000000002-req-b", "compatibility": "c-b"}
            from verification_lifecycle.admission import memory_context
            status_mem_ctx = memory_context(memory=mem_64, dedicated=False)
            with patch.object(batch, "read_io_state", return_value=pressured), \
                    patch.object(batch, "memory_context", return_value=status_mem_ctx):
                with patch.object(self.queue, "status", return_value={
                    "paused": None, "capacity": {"workers": 12},
                    "runs": [req_cap_a], "operations": [running_den_b],
                }):
                    status_blocked = batch.status_details(self.queue)
                self.assertEqual(status_blocked["runs"][0]["admission_state"], "blocked")
                self.assertEqual(status_blocked["runs"][0]["first_blocker"]["kind"], "io_pressure")

                with patch.object(self.queue, "status", return_value={
                    "paused": None, "capacity": {"workers": 12},
                    "runs": [req_cap_b], "operations": [running_den_a],
                }):
                    status_allowed = batch.status_details(self.queue)
                self.assertEqual(status_allowed["runs"][0]["admission_state"], "admissible")

            # Replay: recorded trace of cold B running blocks capture until B finishes (dt=5s);
            # recorded trace of warm A running lets capture start immediately (0s io wait).
            def _replay_capture_wait(running_stage, req):
                batch_entry = {
                    "ticket": "00000000000000000001-batch", "kind": "batch", "state": "running",
                    "phase": "execution", "name": "verification batch", "members": ["00000000000000000001-req"],
                    "queued_at": 5.0, "started_at": 5.0, "workers": 2,
                }
                req_running = {
                    "ticket": "00000000000000000001-req", "kind": "request", "state": "sharing",
                    "name": "den:test:rust", "compatibility": "c-r", "queued_at": 5.0, "workers": 2,
                    "admissions": [running_stage], "plan": den_plan,
                }
                cap_batch = {
                    "ticket": "00000000000000000002-batch", "kind": "batch", "state": "running",
                    "phase": "capture", "name": "verification batch", "members": [req["ticket"]],
                    "queued_at": 10.0, "started_at": 10.0, "workers": 1,
                }
                cap_batch_exec = {**cap_batch, "phase": "execution"}
                req_sharing = {**req, "state": "sharing"}
                header = {
                    "version": 1, "capacity": 12, "batch_limit": 8,
                    "platform": "linux", "dedicated": False, "memory_total_mib": 64 * MIB_PER_GIB,
                    "io_pressure": {"pressured": True, "expanded": False, "healthy_since": None,
                                    "last_at": 10.0, "last_avg60": 14.0},
                }
                stage_row = queue_trace.project(
                    {**running_stage, "batch": batch_entry["ticket"], "started_at": 5.0},
                    warm_builds=warm, record_cold=True,
                )
                lines = [
                    json.dumps(header),
                    json.dumps({"at": 5.0, "monotonic_delta": 0.0, "changes": {
                        f"{req_running['ticket']}.lease": queue_trace.project(req_running, warm_builds=warm, record_cold=True),
                        f"{batch_entry['ticket']}.lease": queue_trace.project(batch_entry),
                        f"{running_stage['ticket']}.resource": stage_row,
                    }}),
                    json.dumps({"at": 10.0, "monotonic_delta": 5.0, "changes": {
                        f"{req['ticket']}.lease": queue_trace.project(req, warm_builds=warm, record_cold=True),
                        f"{cap_batch['ticket']}.lease": queue_trace.project(cap_batch),
                    }}),
                    json.dumps({"at": 11.0, "monotonic_delta": 6.0, "changes": {
                        f"{req['ticket']}.lease": queue_trace.project(req_sharing, warm_builds=warm, record_cold=True),
                        f"{cap_batch['ticket']}.lease": queue_trace.project(cap_batch_exec),
                    }}),
                    json.dumps({"at": 15.0, "monotonic_delta": 10.0, "changes": {
                        f"{running_stage['ticket']}.resource": None,
                        f"{batch_entry['ticket']}.lease": None,
                        f"{req_running['ticket']}.lease": None,
                    }}),
                    json.dumps({"at": 16.0, "monotonic_delta": 11.0, "changes": {
                        f"{cap_batch['ticket']}.lease": None,
                        f"{req['ticket']}.lease": None,
                    }}),
                ]
                return replay(lines)[req["ticket"]]

            replay_blocked = _replay_capture_wait(running_den_b, req_cap_a)
            replay_allowed = _replay_capture_wait(running_den_a, req_cap_b)
            self.assertEqual(replay_blocked["first_blocker"]["kind"], "io_pressure")
            self.assertGreaterEqual(replay_blocked["wait"], 5.0)
            self.assertIsNone(replay_allowed["first_blocker"])
            self.assertEqual(replay_allowed["wait"], 0.0)

    def test_cleared_recreated_folder_is_cold_and_decided_cold_build_holds_through_first_file_and_failure(self):
        import os
        import shutil
        from verification_plan import catalog

        mem_64 = _mem(64, 60)
        pressured = _eval_samples([{"at": 10.0, "avg60": 14.0}], now=10.0, platform_name="linux")
        cache_root = self.root / "inode-cache"
        den_dir = cache_root / "den"
        den_dir.mkdir(parents=True)
        (den_dir / "initial").write_text("ok", encoding="utf-8")
        env = {"PW_TEST_CAPACITY": "12", "PW_TEST_HOST": "shared", "PW_COMPILER_CACHE_DIR": str(cache_root)}
        den_spec = dict(catalog()["resources"]["den:test:rust"])

        with patch.dict(os.environ, env):
            # 1. Successful build warms this folder's (dev, ino).
            warm_entry = resources.allocated_resources(den_spec, workers=1, environment=env)
            io_pressure.record_warm_builds(self.queue, warm_entry)
            warm = io_pressure.read_warm_builds(self.queue)
            self.assertFalse(io_pressure.is_cold_build(warm_entry, warm_builds=warm))

            # 2. Clear and recreate the folder -> new (dev, ino) -> cold even after a file is written.
            shutil.rmtree(den_dir)
            den_dir.mkdir(parents=True)
            self.assertTrue(io_pressure.is_cold_build(warm_entry, warm_builds=warm))

            # 3. Admit the cold build under IO pressure: cold_build=True is recorded on its running entry.
            from verification_lifecycle.admission import memory_context
            mem_ctx = memory_context(memory=mem_64, dedicated=False)
            with patch.object(resources, "record_io_sample", return_value=pressured):
                with resources.Reservation(
                    self.queue, execution.lock_file, "b1", "den:test:rust", den_spec, 12,
                    order=1, environment=env,
                ) as res:
                    self.assertTrue(res.try_acquire(mem_ctx=mem_ctx))
                    self.assertIs(res.entry["cold_build"], True)

                    # Write the first file into the recreated folder while the build is still running.
                    (den_dir / "first-output").write_text("partial", encoding="utf-8")
                    # A second disk-heavy job (Source capture) must STILL wait until this cold build finishes!
                    cap_cand = {
                        "ticket": "q-cap", "name": "Source capture", "state": "queued",
                        "workers": 1, "locks": ["snapshot"], "shared_locks": [], "order": 2,
                    }
                    blocked = decide_operation(
                        cap_cand, [res.entry], capacity_limit=12, memory=mem_64,
                        io_state=pressured, warm_builds=warm, dedicated=False, platform_name="linux", now=10.0,
                    )
                    self.assertEqual(blocked["admission_state"], "blocked")
                    self.assertEqual(blocked["first_blocker"]["kind"], "io_pressure")

            # 4. After a failed new build (never calls record_warm_builds), the recreated folder is STILL cold.
            self.assertTrue(io_pressure.is_cold_build(warm_entry, warm_builds=io_pressure.read_warm_builds(self.queue)))

    def test_trace_records_decided_cold_build_and_replay_matches_for_warm_cold_and_unreadable_warm_list(self):
        import io
        import os
        from contextlib import redirect_stdout
        from verification_lifecycle import queue_trace
        from verification_plan import expand

        cache_root = self.root / "trace-cache"
        warm_dir = cache_root / "den"
        warm_dir.mkdir(parents=True)
        (warm_dir / "crate").write_text("warm", encoding="utf-8")
        cold_dir = self.root / "trace-cold-cache" / "den"
        den_plan = {"names": ["den:test:rust"], "stages": expand(["den:test:rust"])}

        def _record_and_replay(tag, *, warm_build):
            qdir = self.root / f"rec-246-{tag}"
            hdir = self.root / f"hist-246-{tag}"
            qdir.mkdir()
            hdir.mkdir()
            q = execution.Queue(qdir, hdir)
            with q.locked():
                io_pressure.record_io_sample(q, now=5.0, avg60=14.0, platform_name="linux", dedicated=False)
            folder = str((warm_dir if warm_build else cold_dir).resolve())
            if warm_build:
                io_pressure.record_warm_build(q, folder, now=1.0)
            req_build = {
                "ticket": "00000000000000000001-req", "kind": "request", "state": "sharing",
                "name": "den:test:rust", "compatibility": "c-b", "queued_at": 5.0, "workers": 2,
                "admissions": [{"locks": ["rust"], "shared_locks": [], "workers": 2,
                                "build_cache_paths": [folder]}],
                "plan": den_plan,
            }
            batch_build = {
                "ticket": "00000000000000000001-batch", "kind": "batch", "state": "running",
                "phase": "execution", "name": "verification batch", "members": [req_build["ticket"]],
                "queued_at": 5.0, "started_at": 5.0, "workers": 2,
            }
            stage_build = {
                "ticket": "00000000000000000001-stage", "batch": batch_build["ticket"],
                "name": "den:test:rust", "state": "running", "workers": 2,
                "locks": ["rust"], "shared_locks": [], "order": 1, "started_at": 5.0,
                "memory_mib": 4096, "memory_source": "worker_default",
                "build_cache_paths": [folder], "cold_build": not warm_build,
            }
            (qdir / f"{req_build['ticket']}.lease").write_text(json.dumps(req_build), encoding="utf-8")
            (qdir / f"{batch_build['ticket']}.lease").write_text(json.dumps(batch_build), encoding="utf-8")
            (qdir / f"{stage_build['ticket']}.resource").write_text(json.dumps(stage_build), encoding="utf-8")

            req_cap = {
                "ticket": "00000000000000000002-req", "kind": "request", "state": "queued",
                "name": "comments:check", "compatibility": "c-c", "queued_at": 10.0, "workers": 1,
                "admissions": [{"locks": ["docs"], "shared_locks": ["docs"], "workers": 1}],
                "plan": {"names": ["comments:check"], "stages": [{"kind": "task", "name": "comments:check"}]},
            }
            batch_cap = {
                "ticket": "00000000000000000002-batch", "kind": "batch", "state": "running",
                "phase": "capture", "name": "verification batch", "members": [req_cap["ticket"]],
                "queued_at": 10.0, "started_at": 10.0, "workers": 1,
            }

            times = [5.0, 10.0, 11.0, 15.0, 16.0]
            idx = {"n": 0}
            mono = {"n": 0}

            def _mono():
                c = mono["n"]
                mono["n"] += 1
                return 5.0 if c == 0 else times[min(c - 1, len(times) - 1)]

            def _wall():
                return times[min(idx["n"], len(times) - 1)]

            def _sleep(_dt):
                idx["n"] += 1
                if idx["n"] == 1:
                    (qdir / f"{req_cap['ticket']}.lease").write_text(json.dumps(req_cap), encoding="utf-8")
                    (qdir / f"{batch_cap['ticket']}.lease").write_text(json.dumps(batch_cap), encoding="utf-8")
                elif idx["n"] == 2:
                    (qdir / f"{req_cap['ticket']}.lease").write_text(
                        json.dumps({**req_cap, "state": "sharing"}), encoding="utf-8",
                    )
                    (qdir / f"{batch_cap['ticket']}.lease").write_text(
                        json.dumps({**batch_cap, "phase": "execution"}), encoding="utf-8",
                    )
                elif idx["n"] == 3:
                    (qdir / f"{stage_build['ticket']}.resource").unlink()
                    (qdir / f"{batch_build['ticket']}.lease").unlink()
                    (qdir / f"{req_build['ticket']}.lease").unlink()
                elif idx["n"] == 4:
                    (qdir / f"{batch_cap['ticket']}.lease").unlink()
                    (qdir / f"{req_cap['ticket']}.lease").unlink()

            buf = io.StringIO()
            with patch.dict(os.environ, {"PW_TEST_EXECUTION_ROOT": str(qdir), "PW_TEST_CAPACITY": "12",
                                         "PW_TEST_HOST": "shared"}), \
                    patch.object(sys, "platform", "linux"), \
                    patch("verification_lifecycle.queue_trace.host_memory_mib",
                          return_value={"total_mib": 64 * MIB_PER_GIB}), \
                    patch("verification_lifecycle.queue_trace.read_io_some_avg60", return_value=14.0), \
                    patch("verification_lifecycle.queue_trace.time.monotonic", side_effect=_mono), \
                    patch("verification_lifecycle.queue_trace.time.time", side_effect=_wall), \
                    patch("verification_lifecycle.queue_trace.time.sleep", side_effect=_sleep), \
                    redirect_stdout(buf):
                queue_trace.record(11.0, history_root=hdir)
            lines = [line for line in buf.getvalue().splitlines() if line.strip()]
            return replay(lines)[req_cap["ticket"]]

        # Warm build + capture run side by side under IO pressure when recorded and replayed.
        warm_row = _record_and_replay("warm", warm_build=True)
        self.assertIsNone(warm_row["first_blocker"])
        self.assertEqual(warm_row["wait"], 0.0)

        # Cold build + capture: capture waits until the cold build finishes in both.
        cold_row = _record_and_replay("cold", warm_build=False)
        self.assertEqual(cold_row["first_blocker"]["kind"], "io_pressure")
        self.assertGreaterEqual(cold_row["wait"], 5.0)

        # Unreadable warm-builds.json -> read_warm_builds returns None, project omits cold_build,
        # and is_cold_build returns None (unknown, never guesses cold).
        bad_hist = self.root / "bad-warm-hist"
        bad_hist.mkdir()
        (bad_hist / io_pressure.WARM_BUILD_FILE).write_text("{corrupt json", encoding="utf-8")
        bad_q = execution.Queue(self.root / "bad-warm-q", bad_hist)
        warm_none = io_pressure.read_warm_builds(bad_q)
        self.assertIsNone(warm_none)
        waiting_entry = {
            "ticket": "00000000000000000009-wait", "name": "den:test:rust", "state": "queued",
            "workers": 2, "locks": ["rust"], "shared_locks": [],
            "build_cache_paths": [str(warm_dir.resolve())],
        }
        projected = queue_trace.project(waiting_entry, warm_builds=warm_none, record_cold=True)
        self.assertNotIn("cold_build", projected)
        self.assertIsNone(io_pressure.is_cold_build(projected, warm_builds=None))


if __name__ == "__main__":
    unittest.main()
