"""Behavioral and unit tests for the shared `thinmint` profile (RE02 / RE05)."""

import copy
import json
import os
from pathlib import Path
import signal
import stat
import subprocess
import sys
import tempfile
import textwrap
import time
import unittest
from unittest.mock import patch

import verification_batch as batch
from verification_lifecycle import thinmint
import verification_plan as plan
import verification_resources as resources
from verification_tests.support import SCRIPT, execution


def _write_executable(path, source):
    path.write_text(textwrap.dedent(source), encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)
    return path


def _wait_for(predicate, procs=(), timeout=30.0, describe=None):
    deadline = time.monotonic() + timeout
    while not predicate():
        for proc in procs:
            if proc is not None and proc.poll() is not None:
                out, err = proc.communicate()
                raise AssertionError(
                    f"watched process exited early with code {proc.returncode}: stderr={err!r} stdout={out!r}"
                )
        if time.monotonic() >= deadline:
            states = [(proc.pid, proc.poll()) for proc in procs if proc is not None]
            detail = describe() if describe is not None else "condition not met"
            raise AssertionError(f"timed out after {timeout:.1f}s waiting for {detail}; procs={states}")
        time.sleep(0.05)


def _stop_proc(proc, timeout=10.0):
    if proc is None:
        return
    if proc.poll() is None:
        proc.terminate()
    try:
        proc.wait(timeout=timeout)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait(timeout=5.0)


class ThinmintCatalogAndDemandTests(unittest.TestCase):
    def test_catalog_declares_exact_thinmint_profile_and_rejects_mutations(self):
        real = plan.catalog()
        self.assertEqual(
            real["resources"]["thinmint"],
            {"locks": ["go"], "shared_locks": ["go"], "workers": "quarter"},
        )
        # Prefix variants, explicit exclusive, and unknown names stay outside shared catalog.
        for name in ("thinmint-exclusive", "thinmint-LC01", "thinmint-LC03-timing", "ThinMint", "thinmint2"):
            self.assertNotIn(name, real["resources"])

        base = json.loads(plan.CATALOG.read_text())
        shared_name = next(name for name, spec in base["resources"].items() if spec["workers"] == "shared")

        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / "verification-plan.json"

            def load(mutated):
                path.write_text(json.dumps(mutated))
                with patch.object(plan, "CATALOG", path):
                    return plan.catalog()

            # quarter is rejected on any non-thinmint profile.
            mutated = copy.deepcopy(base)
            mutated["resources"][shared_name]["workers"] = "quarter"
            with self.subTest(case="quarter_on_other"), self.assertRaises(ValueError):
                load(mutated)

            # floor, ceiling, wildcard, missing shared_locks, and non-quarter workers are rejected on thinmint.
            bad_overrides = [
                ("floor", {"floor": 2}),
                ("ceiling", {"ceiling": 2}),
                ("wildcard", {"locks": ["*"], "shared_locks": []}),
                ("exclusive_go", {"locks": ["go"], "shared_locks": []}),
                ("workers_shared", {"workers": "shared"}),
                ("workers_all", {"workers": "all"}),
                ("workers_int", {"workers": 2}),
            ]
            for label, override in bad_overrides:
                mutated = copy.deepcopy(base)
                mutated["resources"]["thinmint"].update(override)
                with self.subTest(case=label), self.assertRaises(ValueError):
                    load(mutated)

    def test_quarter_demand_across_capacities_dedicated_hosts_and_caller_caps(self):
        real = plan.catalog()
        spec = real["resources"]["thinmint"]
        expected = {1: 1, 2: 1, 3: 1, 4: 1, 6: 1, 8: 2, 12: 3, 36: 9, 48: 12}
        for cap, want in expected.items():
            for dedicated in (False, True):
                with patch.object(resources, "capacity", return_value=cap), \
                        patch.object(resources, "dedicated_host", return_value=dedicated):
                    self.assertEqual(resources.demand(spec, cap), want)
                    if want > 1:
                        self.assertEqual(resources.demand(spec, 1), 1)
                        self.assertEqual(resources.demand(spec, want - 1), want - 1)
                    self.assertEqual(resources.demand(spec, cap + 10), want)

        # Default shared policy remains unchanged.
        shared_spec = next(s for s in real["resources"].values() if s["workers"] == "shared" and "ceiling" not in s)
        with patch.object(resources, "capacity", return_value=12), \
                patch.object(resources, "dedicated_host", return_value=False):
            self.assertEqual(resources.demand(shared_spec, 12), 6)
        with patch.object(resources, "capacity", return_value=12), \
                patch.object(resources, "dedicated_host", return_value=True):
            self.assertEqual(resources.demand(shared_spec, 12), 12)

    def test_label_validation_and_lock_source_classification(self):
        for valid in ("LC03", "LC03-timing", "card_1.2-a", "A" * 80, "0"):
            self.assertEqual(thinmint.validate_label(valid), valid)
        for invalid in ("", "A" * 81, "bad space", "bad/slash", "bad:colon", "bad\n", "LC03;rm"):
            with self.subTest(invalid=invalid), self.assertRaises(ValueError):
                thinmint.validate_label(invalid)

        self.assertIs(thinmint.lock_source, resources.lock_source)
        self.assertIsNone(thinmint.lock_source("thinmint", {"locks": ["go"], "shared_locks": ["go"]}))
        self.assertEqual(thinmint.lock_source("thinmint-exclusive", {"locks": ["*"]}), "explicit_measurement")
        self.assertEqual(thinmint.lock_source("thinmint-LC01", {"locks": ["*"]}), "legacy")
        self.assertEqual(thinmint.lock_source("unknown-target", {"locks": ["*"]}), "unknown_fallback")


class ThinmintAdapterTests(unittest.TestCase):
    def test_command_validation_accepts_supported_and_rejects_bypass_attempts(self):
        # Supported commands
        self.assertEqual(thinmint.validate_command(["go", "build", "./..."], {})["single_package"], False)
        self.assertEqual(thinmint.validate_command(["go", "vet", "./..."], {})["single_package"], False)
        self.assertEqual(thinmint.validate_command(["go", "test", "./..."], {})["single_package"], False)
        self.assertEqual(thinmint.validate_command(["go", "test", "./internal/foo"], {})["single_package"], True)
        self.assertEqual(
            thinmint.validate_command(["go", "test", "-tags=integration", "-run", "-race", "./internal/foo"], {})["single_package"],
            True,
        )
        self.assertEqual(
            thinmint.validate_command(["go", "test", "-buildvcs=false", "-run", "-race", "./internal/foo"], {})["single_package"],
            True,
        )
        self.assertEqual(thinmint.validate_command(["thinmint", "scan", "--workers", "0"], {})["scan_workers"], 0)
        self.assertEqual(thinmint.validate_command(["thinmint", "scan", "--workers=4"], {})["scan_workers"], 4)
        self.assertEqual(thinmint.validate_command(["thinmint", "scan"], {})["scan_workers"], None)

        # Rejected commands must point to thinmint-exclusive
        rejected = [
            ([], {}),
            (["bash", "./compare.sh"], {}),
            (["sh", "-c", "go test ./..."], {}),
            (["python3", "script.py"], {}),
            (["go", "run", "./cmd/main.go"], {}),
            (["go", "generate", "./..."], {}),
            (["go", "test", "-p", "4", "./..."], {}),
            (["go", "test", "-p=4", "./..."], {}),
            (["go", "test", "--parallel=2", "./..."], {}),
            (["go", "test", "-cpu", "8", "./..."], {}),
            (["go", "test", "-test.parallel=2", "./..."], {}),
            (["go", "test", "-test.cpu=2", "./..."], {}),
            (["go", "test", "-exec", "qemu", "./..."], {}),
            (["go", "build", "-toolexec=wrapper", "./..."], {}),
            (["go", "vet", "-vettool=/bin/false", "./..."], {}),
            (["go", "test", "-race", "./..."], {}),
            (["go", "test", "-bench=.", "./..."], {}),
            (["go", "test", "-fuzz=FuzzA", "./..."], {}),
            (["go", "test", "-cpuprofile=cpu.out", "./..."], {}),
            (["go", "test", "-memprofile=mem.out", "./..."], {}),
            (["go", "test", "-blockprofile=blk.out", "./..."], {}),
            (["go", "test", "-mutexprofile=mtx.out", "./..."], {}),
            (["go", "test", "-trace=trace.out", "./..."], {}),
            (["go", "test", "-coverprofile=cov.out", "./..."], {}),
            (["go", "test", "-buildvcs", "-race", "./..."], {}),
            (["go", "test", "-buildvcs=true", "-race", "./..."], {}),
            (["go", "test", "-cover", "-race", "./..."], {}),
            (["go", "test", "-v", "-race", "./..."], {}),
            (["go", "test", "-short", "-parallel=2", "./..."], {}),
            (["go", "test", "./..."], {"GOFLAGS": "-p=4"}),
            (["go", "test", "./..."], {"GOFLAGS": "-tags=integration -parallel 2"}),
            (["go", "test", "./..."], {"GOFLAGS": "-race"}),
            (["go", "test", "./..."], {"GOFLAGS": "-exec=myexec"}),
            (["thinmint", "bench"], {}),
            (["thinmint", "convert"], {}),
            (["thinmint", "scan", "--workers", "7"], {}),
            (["thinmint", "scan", "--workers", "-1"], {}),
            (["thinmint", "scan", "--workers", "abc"], {}),
            (["thinmint", "scan", "--workers", "2", "--workers", "3"], {}),
            (["thinmint", "scan", "scan"], {}),
        ]
        for cmd, env in rejected:
            with self.subTest(cmd=cmd, env=env):
                with self.assertRaises(ValueError) as ctx:
                    thinmint.validate_command(cmd, env)
                self.assertIn("thinmint-exclusive", str(ctx.exception))

    def test_inherited_goflags_preserved_alongside_argv_and_effective_widths_bounded(self):
        # Non-width GOFLAGS like -tags preserved alongside argv
        plan_multi = thinmint.validate_command(["go", "test", "./..."], {"GOFLAGS": "-tags=custom -v"})
        env, argv = thinmint.prepare_execution(plan_multi, ["go", "test", "./..."], {"GOFLAGS": "-tags=custom -v"}, 3)
        self.assertIn("-tags=custom", env["GOFLAGS"])
        self.assertIn("-v", env["GOFLAGS"])
        self.assertIn("-p=3", env["GOFLAGS"])
        self.assertEqual(env["GO_TEST_P"], "3")
        self.assertEqual(env["GOMAXPROCS"], "1")
        self.assertEqual(env["GO_TEST_PARALLEL"], "1")
        self.assertEqual(argv, ["go", "test", "-parallel=1", "./..."])
        self.assertLessEqual(int(env["GO_TEST_P"]) * int(env["GOMAXPROCS"]), 3)

        # Single-package CPU-parallel test gets 1 package slot and up to W procs / parallel, respecting lower limits.
        plan_single = thinmint.validate_command(["go", "test", "-run", "TestFoo", "./internal/foo"], {})
        env, argv_single = thinmint.prepare_execution(plan_single, ["go", "test", "-run", "TestFoo", "./internal/foo"], {}, 3)
        self.assertEqual((env["GO_TEST_P"], env["GOMAXPROCS"], env["GO_TEST_PARALLEL"]), ("1", "3", "3"))
        self.assertEqual(argv_single, ["go", "test", "-parallel=3", "-run", "TestFoo", "./internal/foo"])

        env_capped, argv_capped = thinmint.prepare_execution(
            plan_single, ["go", "test", "-run", "TestFoo", "./internal/foo"], {"GOMAXPROCS": "3", "GO_TEST_PARALLEL": "1"}, 3
        )
        self.assertEqual((env_capped["GO_TEST_P"], env_capped["GOMAXPROCS"], env_capped["GO_TEST_PARALLEL"]), ("1", "3", "1"))
        self.assertEqual(argv_capped, ["go", "test", "-parallel=1", "-run", "TestFoo", "./internal/foo"])

        # Inherited GOFLAGS=-p=N is accepted only when inherited=True; other overrides stay rejected.
        self.assertEqual(
            thinmint.validate_command(["go", "test", "./internal/foo"], {"GOFLAGS": "-trimpath -p=3 -tags=custom"}, inherited=True)["single_package"],
            True,
        )
        with self.assertRaises(ValueError):
            thinmint.validate_command(["go", "test", "./internal/foo"], {"GOFLAGS": "-trimpath -p=3 -parallel=2"}, inherited=True)

        # Serial work stays at 1.
        env_serial, _ = thinmint.prepare_execution(plan_single, ["go", "test", "./internal/foo"], {}, 1)
        self.assertEqual((env_serial["GO_TEST_P"], env_serial["GOMAXPROCS"], env_serial["GO_TEST_PARALLEL"]), ("1", "1", "1"))

        # thinmint scan caps admission to min(requested, 6, explicit_workers>0) and rewrites --workers.
        scan_auto = thinmint.validate_command(["thinmint", "scan", "--workers", "0"], {})
        self.assertEqual(thinmint.admission_ceiling(scan_auto, 12), 6)
        env_s, argv_s = thinmint.prepare_execution(scan_auto, ["thinmint", "scan", "--workers", "0"], {}, 3)
        self.assertEqual(env_s["GOMAXPROCS"], "3")
        self.assertIn("--workers=3", argv_s)

        scan_two = thinmint.validate_command(["thinmint", "scan", "--workers=2"], {})
        self.assertEqual(thinmint.admission_ceiling(scan_two, 12), 2)
        env_s2, argv_s2 = thinmint.prepare_execution(scan_two, ["thinmint", "scan", "--workers=2"], {"GOMAXPROCS": "1"}, 3)
        self.assertEqual(env_s2["GOMAXPROCS"], "1")
        self.assertIn("--workers=1", argv_s2)

        scan_six = thinmint.validate_command(["thinmint", "scan", "--workers", "6"], {})
        self.assertEqual(thinmint.admission_ceiling(scan_six, 12), 6)
        env_s6, argv_s6 = thinmint.prepare_execution(scan_six, ["thinmint", "scan", "--workers", "6"], {}, 3)
        self.assertEqual(env_s6["GOMAXPROCS"], "3")
        self.assertIn("--workers=3", argv_s6)


@unittest.skipIf(os.name == "nt", "POSIX file locks and executable fixtures")
class ThinmintRunExecutionTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="thinmint-exec-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.queue_root = self.root / "queue"
        self.bin_dir = self.root / "bin"
        self.bin_dir.mkdir()
        self.target_repo = self.root / "target-repo"
        self.target_repo.mkdir()
        self.base_env = {
            key: value for key, value in os.environ.items()
            if not key.startswith(("PW_TEST_", "GO_TEST_"))
            and key not in {"GOMAXPROCS", "GOFLAGS"}
        }
        self.base_env.update({
            "PATH": f"{self.bin_dir}{os.pathsep}{os.environ.get('PATH', '')}",
            "PW_TEST_EXECUTION_ROOT": str(self.queue_root),
            "PW_TEST_CAPACITY": "12",
            "GOCACHE": str(self.root / "gocache"),
        })

        self.fake_go = _write_executable(
            self.bin_dir / "go",
            """\
            #!/usr/bin/env python3
            import json, os, sys, time
            from pathlib import Path
            if sys.argv[1:3] == ["env", "GOCACHE"]:
                print(os.environ.get("GOCACHE", ""))
                sys.exit(0)
            record = os.environ.get("TM_RECORD")
            if record:
                Path(record).write_text(json.dumps({
                    "argv": sys.argv[1:],
                    "cwd": os.getcwd(),
                    "GO_TEST_P": os.environ.get("GO_TEST_P"),
                    "GO_TEST_PARALLEL": os.environ.get("GO_TEST_PARALLEL"),
                    "GOMAXPROCS": os.environ.get("GOMAXPROCS"),
                    "GOFLAGS": os.environ.get("GOFLAGS"),
                    "PW_TEST_WORKERS": os.environ.get("PW_TEST_WORKERS"),
                    "ticket": os.environ.get("PW_TEST_EXECUTION_TICKET"),
                }))
            ready = os.environ.get("TM_READY")
            if ready:
                Path(ready).write_text("ready")
            gate = os.environ.get("TM_GATE")
            if gate:
                while not Path(gate).exists():
                    time.sleep(0.02)
            sys.exit(int(os.environ.get("TM_EXIT", "0")))
            """,
        )
        self.fake_thinmint = _write_executable(
            self.bin_dir / "thinmint",
            """\
            #!/usr/bin/env python3
            import json, os, sys
            from pathlib import Path
            record = os.environ.get("TM_RECORD")
            if record:
                Path(record).write_text(json.dumps({
                    "argv": sys.argv[1:],
                    "GOMAXPROCS": os.environ.get("GOMAXPROCS"),
                    "PW_TEST_WORKERS": os.environ.get("PW_TEST_WORKERS"),
                }))
            sys.exit(0)
            """,
        )

    def _run_cli(self, args, env=None, cwd=None):
        return subprocess.run(
            [sys.executable, str(SCRIPT), *args],
            env=env or self.base_env,
            cwd=str(cwd or self.target_repo),
            capture_output=True,
            text=True,
        )

    def _popen_cli(self, args, env=None, cwd=None):
        return subprocess.Popen(
            [sys.executable, str(SCRIPT), *args],
            env=env or self.base_env,
            cwd=str(cwd or self.target_repo),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )

    def _status(self):
        result = self._run_cli(["status"])
        self.assertEqual(result.returncode, 0, result.stderr)
        return json.loads(result.stdout)

    def test_overlapping_thinmint_children_distinct_labels_and_scheduler_revision_from_scheduler_checkout(self):
        # Give target_repo its own git HEAD distinct from scheduler checkout HEAD.
        subprocess.run(["git", "init", "-q"], cwd=self.target_repo, check=True)
        subprocess.run(["git", "config", "user.email", "test@example.invalid"], cwd=self.target_repo, check=True)
        subprocess.run(["git", "config", "user.name", "Test"], cwd=self.target_repo, check=True)
        (self.target_repo / "file.txt").write_text("x\n")
        subprocess.run(["git", "add", "file.txt"], cwd=self.target_repo, check=True)
        subprocess.run(["git", "commit", "-q", "-m", "init"], cwd=self.target_repo, check=True)
        target_sha = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=self.target_repo, text=True).strip()
        sched_sha = subprocess.check_output(
            ["git", "rev-parse", "HEAD"], cwd=SCRIPT.resolve().parents[1], text=True
        ).strip()
        self.assertNotEqual(target_sha, sched_sha)

        ready1, ready2, gate = self.root / "r1", self.root / "r2", self.root / "gate"
        rec1, rec2 = self.root / "rec1.json", self.root / "rec2.json"
        env1 = {**self.base_env, "TM_READY": str(ready1), "TM_GATE": str(gate), "TM_RECORD": str(rec1)}
        env2 = {**self.base_env, "TM_READY": str(ready2), "TM_GATE": str(gate), "TM_RECORD": str(rec2),
                "PW_TEST_WORKERS": "2"}

        p1 = self._popen_cli(["run", "--name", "thinmint", "--label", "LC03", "--", "go", "test", "./..."], env=env1)
        p2 = self._popen_cli(["run", "--name", "thinmint", "--label", "LC04", "--", "go", "test", "./pkg/a"], env=env2)
        completed = False
        try:
            _wait_for(lambda: ready1.exists() and ready2.exists(), procs=(p1, p2))
            status = self._status()
            self.assertEqual(len(status["runs"]), 2)
            labels = {r["label"] for r in status["runs"]}
            tickets = {r["ticket"] for r in status["runs"]}
            self.assertEqual(labels, {"LC03", "LC04"})
            self.assertEqual(len(tickets), 2)
            for run_entry in status["runs"]:
                self.assertEqual(run_entry["scheduler_revision"], sched_sha)
                self.assertNotEqual(run_entry["scheduler_revision"], target_sha)
            # Total reserved is 3 + 2 = 5 <= 12
            self.assertEqual(status["capacity"]["reserved"], 5)
            # Ensure command lines / env never leak into status
            status_text = json.dumps(status)
            self.assertNotIn("TM_RECORD", status_text)
            gate.write_text("go")
            self.assertEqual(p1.wait(timeout=30.0), 0)
            self.assertEqual(p2.wait(timeout=30.0), 0)
            completed = True
        finally:
            if not completed:
                gate.write_text("go")
                _stop_proc(p1)
                _stop_proc(p2)

        d1 = json.loads(rec1.read_text())
        d2 = json.loads(rec2.read_text())
        self.assertEqual(d1["PW_TEST_WORKERS"], "3")
        self.assertEqual(d2["PW_TEST_WORKERS"], "2")
        self.assertEqual(d2["GO_TEST_P"], "1")
        self.assertEqual(d2["GOMAXPROCS"], "2")
        self.assertEqual(d2["GO_TEST_PARALLEL"], "2")
        self.assertNotEqual(d1["ticket"], d2["ticket"])
        self.assertEqual(self._status()["runs"], [])

    def test_wildcard_exclusive_blocks_thinmint_and_reports_lock_source_and_earlier_waiter(self):
        ready_tm, gate_tm = self.root / "r_tm", self.root / "g_tm"
        ready_ex, gate_ex = self.root / "r_ex", self.root / "g_ex"
        env_tm = {**self.base_env, "TM_READY": str(ready_tm), "TM_GATE": str(gate_tm)}
        env_ex = {**self.base_env, "TM_READY": str(ready_ex), "TM_GATE": str(gate_ex)}

        # Start thinmint #1, queue thinmint-exclusive #2, then queue thinmint #3.
        p1 = self._popen_cli(["run", "--name", "thinmint", "--label", "T1", "--", "go", "test", "./..."], env=env_tm)
        p2 = None
        p3 = None
        completed = False
        try:
            _wait_for(ready_tm.exists, procs=(p1,))
            p2 = self._popen_cli(["run", "--name", "thinmint-exclusive", "--label", "T2", "--", "go", "test", "./..."], env=env_ex)
            _wait_for(
                lambda: any(r["name"] == "thinmint-exclusive" and r["state"] == "queued" for r in self._status()["runs"]),
                procs=(p1, p2),
            )
            p3 = self._popen_cli(["run", "--name", "thinmint", "--label", "T3", "--", "go", "test", "./..."], env=env_tm)
            _wait_for(
                lambda: any(r.get("label") == "T3" and r["state"] == "queued" and r.get("blocking_ticket")
                            for r in self._status()["runs"]),
                procs=(p1, p2, p3),
            )
            status = self._status()
            by_label = {r.get("label"): r for r in status["runs"]}
            t2, t3 = by_label["T2"], by_label["T3"]
            op_t2 = next(
                op for op in status["operations"]
                if op.get("batch") == t2["ticket"] or op["ticket"] == t2.get("reservation")
            )
            self.assertNotEqual(op_t2["ticket"], t2["ticket"])
            self.assertEqual(t2["lock_source"], "explicit_measurement")
            self.assertEqual(t3["blocking_ticket"], op_t2["ticket"])
            self.assertEqual(t3["earlier_operation"]["ticket"], op_t2["ticket"])
            self.assertEqual(t3["earlier_operation"]["name"], "thinmint-exclusive")
            self.assertEqual(t3["relevant_lock"], "*")
            self.assertEqual(t3["lock_source"], "explicit_measurement")
            self.assertEqual(t3["required_workers"], 3)
            self.assertEqual(t3["free_workers"], 9)

            # Release #1 so #2 starts; #3 must remain blocked by running #2.
            gate_tm.write_text("go")
            self.assertEqual(p1.wait(timeout=30.0), 0)
            _wait_for(ready_ex.exists, procs=(p2, p3))
            status2 = self._status()
            t3_running = next(r for r in status2["runs"] if r.get("label") == "T3")
            self.assertEqual(t3_running["state"], "queued")
            self.assertEqual(t3_running["blocking_ticket"], op_t2["ticket"])
            self.assertEqual(t3_running["lock_source"], "explicit_measurement")

            # Release #2 so both #2 and #3 complete cleanly.
            gate_ex.write_text("go")
            self.assertEqual(p2.wait(timeout=30.0), 0)
            self.assertEqual(p3.wait(timeout=30.0), 0)
            completed = True
        finally:
            if not completed:
                gate_tm.write_text("go")
                gate_ex.write_text("go")
                _stop_proc(p1)
                _stop_proc(p2)
                _stop_proc(p3)
        self.assertEqual(self._status()["runs"], [])

    def test_scan_execution_and_rejected_commands_take_no_lease(self):
        rec = self.root / "scan.json"
        env = {**self.base_env, "TM_RECORD": str(rec)}
        res = self._run_cli(["run", "--name", "thinmint", "--label", "SCAN", "--", "thinmint", "scan", "--workers", "6"], env=env)
        self.assertEqual(res.returncode, 0, res.stderr)
        data = json.loads(rec.read_text())
        self.assertEqual(data["GOMAXPROCS"], "3")
        self.assertIn("--workers=3", data["argv"])

        bad = self._run_cli(["run", "--name", "thinmint", "--label", "BAD", "--", "bash", "./compare.sh"])
        self.assertNotEqual(bad.returncode, 0)
        self.assertIn("thinmint-exclusive", bad.stderr)
        self.assertEqual(self._status()["runs"], [])

        bad_label = self._run_cli(["run", "--name", "thinmint", "--label", "bad/label", "--", "go", "test", "./..."])
        self.assertNotEqual(bad_label.returncode, 0)
        self.assertEqual(self._status()["runs"], [])

    def test_unrelated_history_under_thinmint_is_ignored(self):
        queue = execution.Queue(self.queue_root, self.root / "history")
        history_path = queue.history / "durations.json"
        history_path.write_text(json.dumps({"thinmint": [999.0, 999.0, 999.0]}))
        spec = plan.catalog()["resources"]["thinmint"]
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12"}), \
                resources.Reservation(queue, execution.lock_file, "b", "thinmint", spec, 12) as res:
            self.assertIsNone(res.entry["estimate"])

    def test_legacy_status_record_reports_unknown_scheduler_revision_and_capacity_block(self):
        queue = execution.Queue(self.queue_root, self.root / "history")
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12"}), \
                execution.Lease(queue, "legacy-job", 10, {"kind": "invocation", "state": "running"}) as busy_lease, \
                resources.Reservation(queue, execution.lock_file, busy_lease.entry["ticket"], "legacy-job",
                                      {"locks": [], "workers": 10}, 12, order=1) as busy_res, \
                execution.Lease(queue, "thinmint", 3, {"kind": "invocation", "state": "queued"}) as wait_lease, \
                resources.Reservation(queue, execution.lock_file, wait_lease.entry["ticket"], "thinmint",
                                      plan.catalog()["resources"]["thinmint"], 12, order=2) as wait_res:
            busy_lease.entry.pop("scheduler_revision", None)
            busy_res.entry.update(state="running", admitted_workers=10)
            busy_res.write()
            busy_lease.write()
            wait_lease.entry.pop("scheduler_revision", None)
            wait_lease.write()
            status = batch.status_details(queue)
            by_name = {r["name"]: r for r in status["runs"]}
            self.assertEqual(by_name["legacy-job"]["scheduler_revision"], "unknown")
            wait_status = by_name["thinmint"]
            self.assertEqual(wait_status["scheduler_revision"], "unknown")
            self.assertEqual(wait_status["blocked_on"], "worker capacity")
            self.assertEqual(wait_status["required_workers"], 3)
            self.assertEqual(wait_status["free_workers"], 2)

    def test_status_reports_retained_grant_after_release_excess_and_simultaneous_reservations(self):
        queue = execution.Queue(self.queue_root, self.root / "history")
        spec = plan.catalog()["resources"]["thinmint"]
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12"}), \
                execution.Lease(queue, "thinmint", 3, {"kind": "invocation", "state": "running"}) as lease, \
                resources.Reservation(queue, execution.lock_file, lease.entry["ticket"], "thinmint",
                                      spec, 12, order=1) as res_a, \
                resources.Reservation(queue, execution.lock_file, lease.entry["ticket"], "go:extra",
                                      {"locks": [], "workers": 2}, 12, order=2) as res_b:
            self.assertTrue(res_a.try_acquire())
            self.assertTrue(res_b.try_acquire())
            # Release excess down from 3 to 1 while admitted_workers remains 3.
            res_a.release_excess(1)
            status = batch.status_details(queue)
            entry = next(r for r in status["runs"] if r["ticket"] == lease.entry["ticket"])
            self.assertEqual(entry["requested_max"], 3)
            self.assertEqual(entry["current_grant"], 1)
            self.assertEqual(len(entry["reservations"]), 2)
            by_res = {r["ticket"]: r for r in entry["reservations"]}
            self.assertEqual(by_res[res_a.entry["ticket"]]["current_grant"], 1)
            self.assertEqual(by_res[res_a.entry["ticket"]]["requested_max"], 3)
            self.assertEqual(by_res[res_b.entry["ticket"]]["current_grant"], 2)

    def test_batch_status_queued_only_and_mixed_orders(self):
        queue = execution.Queue(self.queue_root, self.root / "history")
        spec = plan.catalog()["resources"]["thinmint"]
        q_dir = self.root / "queued-batch"
        q_dir.mkdir(exist_ok=True)
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12"}), \
                execution.Lease(queue, "busy", 10, {"kind": "invocation", "state": "running"}) as busy_lease, \
                resources.Reservation(queue, execution.lock_file, busy_lease.entry["ticket"], "busy",
                                      {"locks": ["other"], "workers": 10}, 12, order=1) as busy_res, \
                execution.Lease(queue, "queued-batch", 3, {"kind": "batch", "state": "running", "directory": str(q_dir)}) as q_lease, \
                resources.Reservation(queue, execution.lock_file, q_lease.entry["ticket"], "thinmint",
                                      spec, 12, order=2) as q_res:
            self.assertTrue(busy_res.try_acquire())
            self.assertFalse(q_res.try_acquire())
            status = batch.status_details(queue)
            entry = next(r for r in status["runs"] if r["ticket"] == q_lease.entry["ticket"])
            self.assertIsNone(entry["current_grant"])
            self.assertEqual(entry["requested_max"], 3)
            self.assertEqual(len(entry["reservations"]), 1)
            op = entry["reservations"][0]
            self.assertIsNone(op["current_grant"])
            self.assertEqual(op["required_workers"], 3)
            self.assertEqual(op["free_workers"], 2)

        # Mixed batch in both reservation orders: keep running/queued identities fixed
        # and swap only order values so queued actually appears first in one subtest.
        for queued_first in (True, False):
            with self.subTest(queued_first=queued_first), \
                    tempfile.TemporaryDirectory(prefix="tm-mixed-") as tmp, \
                    patch.dict(os.environ, {"PW_TEST_CAPACITY": "12"}):
                b_dir = Path(tmp) / "batch"
                b_dir.mkdir()
                mq = execution.Queue(Path(tmp) / "queue", Path(tmp) / "history")
                running_order, queued_order = (2, 1) if queued_first else (1, 2)
                with execution.Lease(mq, "mixed-batch", 5, {"kind": "batch", "state": "running", "directory": str(b_dir)}) as b_lease, \
                        resources.Reservation(mq, execution.lock_file, b_lease.entry["ticket"], "op-running",
                                              {"locks": ["a"], "workers": 2}, 12, order=running_order) as running_op, \
                        resources.Reservation(mq, execution.lock_file, b_lease.entry["ticket"], "op-queued",
                                              {"locks": ["b"], "workers": 3}, 12, order=queued_order) as queued_op:
                    # Force queued_op to stay queued via conflicting holder.
                    with resources.Reservation(mq, execution.lock_file, "blocker", "blocker",
                                               {"locks": queued_op.entry["locks"], "workers": 1}, 12, order=0) as blk:
                        self.assertTrue(blk.try_acquire())
                        self.assertTrue(running_op.try_acquire())
                        self.assertFalse(queued_op.try_acquire())
                        status = batch.status_details(mq)
                        entry = next(r for r in status["runs"] if r["ticket"] == b_lease.entry["ticket"])
                        expected_first = queued_op.entry["ticket"] if queued_first else running_op.entry["ticket"]
                        self.assertEqual(entry["reservations"][0]["ticket"], expected_first)
                        self.assertEqual(entry["current_grant"], running_op.entry["workers"])
                        by_res = {r["ticket"]: r for r in entry["reservations"]}
                        self.assertEqual(by_res[running_op.entry["ticket"]]["current_grant"], running_op.entry["workers"])
                        self.assertIsNone(by_res[queued_op.entry["ticket"]]["current_grant"])
                        self.assertEqual(by_res[queued_op.entry["ticket"]]["blocking_ticket"], blk.entry["ticket"])

    def test_leading_hyphen_label_and_nested_inherited_custody_and_peer_isolation(self):
        rec_lead = self.root / "lead.json"
        res = self._run_cli(
            ["run", "--name", "thinmint", "--label=-LC03", "--", "go", "test", "-run", "TestX", "./pkg/a"],
            env={**self.base_env, "TM_RECORD": str(rec_lead), "GO_TEST_PARALLEL": "1"},
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        lead_data = json.loads(rec_lead.read_text())
        self.assertIn("-parallel=1", lead_data["argv"])
        self.assertIn("-run", lead_data["argv"])
        self.assertIn("TestX", lead_data["argv"])

        # Nested inherited calls inside a shared thinmint parent:
        # 1) Go child with parent GOFLAGS=-p=3 succeeds and stays bounded.
        # 2) thinmint scan child rewrites --workers=3.
        # 3) exclusive escalation (thinmint-exclusive) is rejected.
        # 4) -race escalation is rejected.
        nested_go = self.root / "nested_go.json"
        nested_scan = self.root / "nested_scan.json"
        nested_script = _write_executable(
            self.bin_dir / "nested-driver",
            """\
            #!/usr/bin/env python3
            import os, subprocess, sys
            script = sys.argv[1]
            go_rec, scan_rec = sys.argv[2], sys.argv[3]
            r1 = subprocess.run(
                [sys.executable, script, "run", "--name", "thinmint", "--label", "N1", "--", "go", "test", "./pkg/a"],
                env={**os.environ, "TM_RECORD": go_rec, "GO_TEST_PARALLEL": "1"},
                capture_output=True, text=True,
            )
            if r1.returncode != 0:
                print("r1 failed:", r1.stderr, file=sys.stderr)
                sys.exit(11)
            r2 = subprocess.run(
                [sys.executable, script, "run", "--name", "thinmint", "--label", "N2", "--", "thinmint", "scan", "--workers", "6"],
                env={**os.environ, "TM_RECORD": scan_rec},
                capture_output=True, text=True,
            )
            if r2.returncode != 0:
                print("r2 failed:", r2.stderr, file=sys.stderr)
                sys.exit(12)
            r3 = subprocess.run(
                [sys.executable, script, "run", "--name", "thinmint-exclusive", "--label", "N3", "--", "go", "test", "./..."],
                env=dict(os.environ),
                capture_output=True, text=True,
            )
            if r3.returncode == 0:
                print("r3 should have been rejected", file=sys.stderr)
                sys.exit(13)
            r4 = subprocess.run(
                [sys.executable, script, "run", "--name", "thinmint", "--label", "N4", "--", "go", "test", "-race", "./..."],
                env=dict(os.environ),
                capture_output=True, text=True,
            )
            if r4.returncode == 0:
                print("r4 should have been rejected", file=sys.stderr)
                sys.exit(14)
            sys.exit(0)
            """,
        )
        # Invoke nested-driver via a thinmint-exclusive parent is allowed, so use an admitted shared parent
        # created directly via Queue + Lease + Reservation to test shared custody enforcement.
        queue = execution.Queue(self.queue_root, self.root / "history")
        spec = plan.catalog()["resources"]["thinmint"]
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12"}), \
                execution.Lease(queue, "thinmint", 3, {"kind": "invocation", "label": "SAME"}) as parent_lease, \
                resources.Reservation(queue, execution.lock_file, parent_lease.entry["ticket"], "thinmint",
                                      spec, 12, order=1, metadata={"label": "SAME"}) as parent_res:
            self.assertTrue(parent_res.try_acquire())
            parent_lease.entry.update(
                state="running",
                reservation=parent_res.entry["ticket"],
                admission={"locks": spec["locks"], "shared_locks": spec["shared_locks"], "workers": 3},
            )
            parent_lease.write()
            child_env = {
                **self.base_env,
                "PW_TEST_EXECUTION_TICKET": parent_lease.entry["ticket"],
                "GOFLAGS": "-trimpath -p=3",
                "PW_TEST_WORKERS": "3",
            }
            proc = subprocess.run(
                [str(nested_script), str(SCRIPT), str(nested_go), str(nested_scan)],
                env=child_env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)

        ng = json.loads(nested_go.read_text())
        self.assertEqual(ng["GO_TEST_P"], "1")
        self.assertEqual(ng["GO_TEST_PARALLEL"], "1")
        self.assertIn("-parallel=1", ng["argv"])
        ns = json.loads(nested_scan.read_text())
        self.assertEqual(ns["GOMAXPROCS"], "3")
        self.assertIn("--workers=3", ns["argv"])

        # Same-label peers: failing one releases cleanly without disrupting the surviving peer.
        ready_a, ready_b, gate_b = self.root / "ra", self.root / "rb", self.root / "gb"
        pa = self._popen_cli(
            ["run", "--name", "thinmint", "--label", "DUP", "--", "go", "test", "./..."],
            env={**self.base_env, "TM_READY": str(ready_a), "TM_EXIT": "7"},
        )
        pb = self._popen_cli(
            ["run", "--name", "thinmint", "--label", "DUP", "--", "go", "test", "./..."],
            env={**self.base_env, "TM_READY": str(ready_b), "TM_GATE": str(gate_b)},
        )
        completed = False
        try:
            # pa exits intentionally with code 7 right after writing ready_a, so only watch pb here.
            _wait_for(lambda: ready_a.exists() and ready_b.exists(), procs=(pb,))
            self.assertEqual(pa.wait(timeout=30.0), 7)
            status = self._status()
            self.assertEqual(len(status["runs"]), 1)
            self.assertEqual(status["runs"][0]["label"], "DUP")
            gate_b.write_text("go")
            self.assertEqual(pb.wait(timeout=30.0), 0)
            completed = True
        finally:
            if not completed:
                gate_b.write_text("go")
                _stop_proc(pa)
                _stop_proc(pb)
        self.assertEqual(self._status()["runs"], [])

    def test_inherited_quarter_cap_sibling_isolation_ambiguous_custody_and_native_passthrough(self):
        queue = execution.Queue(self.queue_root, self.root / "history")
        spec = plan.catalog()["resources"]["thinmint"]

        # (a) Wide 12-worker parent with go lock still caps nested thinmint at quarter (3).
        wide_rec = self.root / "wide.json"
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12"}), \
                execution.Lease(queue, "wide-parent", 12, {"kind": "invocation"}) as wide_lease, \
                resources.Reservation(queue, execution.lock_file, wide_lease.entry["ticket"], "wide-parent",
                                      {"locks": ["*"], "workers": 12}, 12, order=1) as wide_res:
            self.assertTrue(wide_res.try_acquire())
            wide_lease.entry.update(state="running", reservation=wide_res.entry["ticket"],
                                    admission={"locks": ["*"], "shared_locks": [], "workers": 12})
            wide_lease.write()
            child = subprocess.run(
                [sys.executable, str(SCRIPT), "run", "--name", "thinmint", "--", "go", "test", "./pkg/a"],
                env={**self.base_env, "PW_TEST_EXECUTION_TICKET": wide_lease.entry["ticket"],
                     "PW_TEST_WORKERS": "12", "TM_RECORD": str(wide_rec)},
                capture_output=True, text=True,
            )
            self.assertEqual(child.returncode, 0, child.stderr)
            self.assertEqual(json.loads(wide_rec.read_text())["PW_TEST_WORKERS"], "3")

            # Native ordinary nested task under a shared parent stays unaffected.
            native_rec = self.root / "native.json"
            native = subprocess.run(
                [sys.executable, str(SCRIPT), "run", "--name", "custom-native-task", "--", "go", "version"],
                env={**self.base_env, "PW_TEST_EXECUTION_TICKET": wide_lease.entry["ticket"],
                     "TM_RECORD": str(native_rec)},
                capture_output=True, text=True,
            )
            self.assertEqual(native.returncode, 0, native.stderr)

        # (b) Ambiguous custody (2 running reservations, no PW_TEST_RESOURCE_FD) fails closed for thinmint.
        # (c) With PW_TEST_RESOURCE_FD pointing to the 1-slot non-Go sibling, thinmint cannot borrow Go sibling.
        bp_dir = self.root / "batch-parent"
        bp_dir.mkdir(exist_ok=True)
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12"}), \
                execution.Lease(queue, "batch-parent", 4, {"kind": "batch", "directory": str(bp_dir)}) as batch_lease, \
                resources.Reservation(queue, execution.lock_file, batch_lease.entry["ticket"], "go-sib",
                                      spec, 12, order=1) as go_res, \
                resources.Reservation(queue, execution.lock_file, batch_lease.entry["ticket"], "non-go-sib",
                                      {"locks": ["frontend"], "workers": 1}, 12, order=2) as nongo_res:
            self.assertTrue(go_res.try_acquire())
            self.assertTrue(nongo_res.try_acquire())
            batch_lease.entry.update(state="running")
            batch_lease.write()

            ambig = subprocess.run(
                [sys.executable, str(SCRIPT), "run", "--name", "thinmint", "--", "go", "test", "./..."],
                env={**self.base_env, "PW_TEST_EXECUTION_TICKET": batch_lease.entry["ticket"]},
                capture_output=True, text=True,
            )
            self.assertNotEqual(ambig.returncode, 0)
            self.assertIn("ambiguous parent custody", ambig.stderr)

            borrow = subprocess.run(
                [sys.executable, str(SCRIPT), "run", "--name", "thinmint", "--", "go", "test", "./..."],
                env={**self.base_env, "PW_TEST_EXECUTION_TICKET": batch_lease.entry["ticket"],
                     "PW_TEST_RESOURCE_FD": str(nongo_res.file.fileno())},
                pass_fds=(nongo_res.file.fileno(),),
                capture_output=True, text=True,
            )
            self.assertNotEqual(borrow.returncode, 0)
            self.assertIn("go", borrow.stderr)

            # Retained PW_TEST_RESOURCE_FD after release_excess succeeds and respects retained width (2, not 3).
            go_res.release_excess(2)
            retained_rec = self.root / "retained.json"
            retained_ok = subprocess.run(
                [sys.executable, str(SCRIPT), "run", "--name", "thinmint", "--", "go", "test", "./pkg/a"],
                env={**self.base_env, "PW_TEST_EXECUTION_TICKET": batch_lease.entry["ticket"],
                     "PW_TEST_RESOURCE_FD": str(go_res.file.fileno()), "TM_RECORD": str(retained_rec)},
                pass_fds=(go_res.file.fileno(),),
                capture_output=True, text=True,
            )
            self.assertEqual(retained_ok.returncode, 0, retained_ok.stderr)
            self.assertEqual(json.loads(retained_rec.read_text())["PW_TEST_WORKERS"], "2")

            # Native ordinary nested task under this shared batch still runs without error.
            native_ok = subprocess.run(
                [sys.executable, str(SCRIPT), "run", "--name", "custom-native-task", "--", "go", "version"],
                env={**self.base_env, "PW_TEST_EXECUTION_TICKET": batch_lease.entry["ticket"]},
                capture_output=True, text=True,
            )
            self.assertEqual(native_ok.returncode, 0, native_ok.stderr)

        # (d) Missing admission metadata without reservations fails closed for thinmint (never invents '*').
        with patch.dict(os.environ, {"PW_TEST_CAPACITY": "12"}), \
                execution.Lease(queue, "bare-parent", 4, {"kind": "invocation"}) as bare_lease:
            bare_lease.entry.update(state="running")
            bare_lease.write()
            missing = subprocess.run(
                [sys.executable, str(SCRIPT), "run", "--name", "thinmint", "--", "go", "test", "./..."],
                env={**self.base_env, "PW_TEST_EXECUTION_TICKET": bare_lease.entry["ticket"]},
                capture_output=True, text=True,
            )
            self.assertNotEqual(missing.returncode, 0)
            self.assertIn("missing parent custody", missing.stderr)

    def test_sigterm_cancellation_releases_lease_without_disrupting_peer(self):
        ready_cancel, gate_cancel = self.root / "rc", self.root / "gc"
        ready_peer, gate_peer = self.root / "rp", self.root / "gp"
        pc = self._popen_cli(
            ["run", "--name", "thinmint", "--label", "CANCEL", "--", "go", "test", "./..."],
            env={**self.base_env, "TM_READY": str(ready_cancel), "TM_GATE": str(gate_cancel)},
        )
        pp = self._popen_cli(
            ["run", "--name", "thinmint", "--label", "SURVIVE", "--", "go", "test", "./..."],
            env={**self.base_env, "TM_READY": str(ready_peer), "TM_GATE": str(gate_peer)},
        )
        completed = False
        try:
            _wait_for(lambda: ready_cancel.exists() and ready_peer.exists(), procs=(pc, pp))
            pc.send_signal(signal.SIGTERM)
            cancel_rc = pc.wait()
            self.assertNotEqual(cancel_rc, 0)
            _wait_for(
                lambda: [r.get("label") for r in self._status()["runs"]] == ["SURVIVE"],
                procs=(pp,),
            )
            gate_peer.write_text("go")
            self.assertEqual(pp.wait(), 0)
            completed = True
        finally:
            if not completed:
                gate_cancel.write_text("go")
                gate_peer.write_text("go")
                _stop_proc(pc)
                _stop_proc(pp)
        self.assertEqual(self._status()["runs"], [])


if __name__ == "__main__":
    unittest.main()
