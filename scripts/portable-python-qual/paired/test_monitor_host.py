"""Exercise host sampling and contamination receipts with bounded OS observations."""

from contextlib import redirect_stdout
import io
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import mock_open, patch

import monitor_host


class HostSamplingTest(unittest.TestCase):
    def test_linux_sample_uses_cpu_and_iowait_deltas(self):
        before = mock_open(read_data="cpu 10 0 10 120 10 0\n")
        after = mock_open(read_data="cpu 16 0 21 200 13 0\n")
        with (
            patch("builtins.open", side_effect=[before.return_value, after.return_value]),
            patch.object(monitor_host.platform, "system", return_value="Linux"),
            patch.object(monitor_host.os, "getloadavg", return_value=(0.254, 0.35, 0.55)),
            patch.object(monitor_host.time, "sleep") as sleep,
        ):
            data = monitor_host.sample_cpu_1s()
        sleep.assert_called_once_with(1.0)
        self.assertEqual((data["idle_pct"], data["iowait_pct"], data["busy_pct"]), (80.0, 3.0, 17.0))
        self.assertEqual(data["loadavg"], [0.25, 0.35, 0.55])

    def test_darwin_sample_ignores_headers_and_uses_last_iostat_interval(self):
        command = ["iostat", "-w", "1", "-c", "2"]
        output = "\n".join([
            "disk0 cpu load average",
            "KB/t tps MB/s us sy id 1m 5m 15m",
            " 0.0 0 0.0 22 8 70 1.00 1.00 1.00",
            "malformed line with enough columns 0.0 0.0",
            " 0.0 0 0.0 4 2 94 0.25 0.50 0.75",
        ])
        fixture = subprocess.CompletedProcess(command, 0, stdout=output)
        with (
            patch.object(monitor_host.platform, "system", return_value="Darwin"),
            patch.object(monitor_host.subprocess, "run", return_value=fixture) as run,
        ):
            data = monitor_host.sample_cpu_1s()
            run.assert_called_once_with(command, capture_output=True, text=True, check=True)
            self.assertEqual((data["idle_pct"], data["user_pct"], data["sys_pct"], data["busy_pct"]), (94, 4, 2, 6))
            self.assertEqual(data["loadavg"], [0.25, 0.5, 0.75])
            run.return_value = subprocess.CompletedProcess(command, 0, stdout="cpu load average")
            with self.assertRaisesRegex(RuntimeError, "unexpected iostat output"):
                monitor_host.sample_cpu_1s()

    def test_process_scan_tracks_children_and_flags_real_competitors(self):
        processes = """PID %CPU USER COMMAND
100 99.0 fixture bash run-paired.sh
101 99.0 fixture python monitor_host.py
102 99.0 fixture TestPY10_PairedBaseline
300  0.5 fixture go test ./...
301 15.0 fixture unrelated-cruncher
302 14.9 fixture unrelated-cruncher
303  0.4 fixture cargo build
304 95.0 fixture bash run-paired.sh
305 96.0 fixture python monitor_host.py
306  1.0 fixture TestPY10_PairedBaseline
307 no-sample fixture cargo build
bad malformed row
"""
        parents = """PID PPID
101 100
102 101
not-a-pid row
"""
        with (
            patch.object(monitor_host.platform, "system", return_value="Linux"),
            patch.object(monitor_host.os, "getpid", return_value=800),
            patch.object(monitor_host.os, "getppid", return_value=801),
            patch.object(monitor_host.subprocess, "run", side_effect=[
                subprocess.CompletedProcess([], 0, stdout=processes),
                subprocess.CompletedProcess([], 0, stdout=parents),
            ]) as run,
        ):
            result = monitor_host.scan_competing_processes({100})
        self.assertEqual([(entry["pid"], entry["pcpu"], entry["matched_build_or_qual"]) for entry in result], [
            (305, 96.0, True), (304, 95.0, True), (301, 15.0, False), (306, 1.0, True), (300, 0.5, True),
        ])
        self.assertEqual([call.args[0] for call in run.call_args_list], [
            ["ps", "-eo", "pid,pcpu,user,args"], ["ps", "-eo", "pid,ppid"],
        ])

    def test_unreadable_process_list_is_never_an_idle_host(self):
        with patch.object(monitor_host.subprocess, "run") as run:
            run.side_effect = subprocess.CalledProcessError(1, ["ps"])
            with self.assertRaises(subprocess.CalledProcessError):
                monitor_host.scan_competing_processes({100})
            self.assertTrue(run.call_args.kwargs["check"])
            run.side_effect = None
            run.return_value = subprocess.CompletedProcess(["ps"], 0, stdout="PID %CPU USER COMMAND\n")
            with self.assertRaisesRegex(RuntimeError, "listed no processes"):
                monitor_host.scan_competing_processes({100})

    def test_unavailable_host_metrics_use_stable_fallback(self):
        with (
            patch.object(monitor_host.os, "getloadavg", side_effect=OSError),
            patch.object(monitor_host.os, "cpu_count", return_value=None),
            patch.object(monitor_host.subprocess, "run") as run,
        ):
            self.assertEqual(monitor_host.read_loadavg(), [0.0, 0.0, 0.0])
            self.assertEqual(monitor_host.logical_cpus(), 1)
            self.assertEqual(monitor_host.list_descendant_pids(set()), set())
            run.assert_not_called()


class HostReceiptTest(unittest.TestCase):
    def invoke(self, command, output, samples, competitors):
        with (
            patch.object(monitor_host.sys, "argv", ["monitor_host.py", *map(str, command), "--out", str(output)]),
            patch.object(monitor_host, "sample_cpu_1s", side_effect=samples),
            patch.object(monitor_host, "scan_competing_processes", return_value=competitors) as scan,
            redirect_stdout(io.StringIO()) as stdout,
        ):
            exit_status = monitor_host.main()
        return exit_status, json.loads(output.read_text(encoding="utf-8")), stdout.getvalue(), scan.call_args_list

    def sample(self, idle):
        return {"ts_utc": "2000-01-01T00:00:00Z", "idle_pct": idle, "loadavg": [0.1, 0.2, 0.3]}

    def test_precheck_publishes_success_and_distinct_contamination_reasons(self):
        with tempfile.TemporaryDirectory() as temporary:
            output = Path(temporary) / "receipts" / "precheck.json"
            command = ["precheck", "--duration", "2", "--min-idle", "90", "--ignore-pid", "123"]
            passed, clean, stdout, scans = self.invoke(command, output, [self.sample(91), self.sample(96)], [])
            self.assertEqual(passed, 0)
            self.assertFalse(clean["contaminated"])
            self.assertEqual(clean["summary"]["mean_idle_pct"], 93.5)
            self.assertIn("PRECHECK CLEAN", stdout)
            self.assertEqual([scan.args[0] for scan in scans], [{123}, {123}])

            failed, dirty, stdout, _ = self.invoke(
                command, output, [self.sample(95), self.sample(80)], [{"pid": 456}],
            )
            self.assertEqual(failed, 1)
            self.assertTrue(dirty["contaminated"])
            self.assertEqual(dirty["summary"]["min_idle_pct"], 80)
            self.assertEqual(dirty["summary"]["competing_process_events"], 2)
            self.assertIn("idle below threshold", dirty["contamination_reasons"][0])
            self.assertIn("detected competing processes", dirty["contamination_reasons"][1])
            self.assertIn("PRECHECK CONTAMINATED", stdout)

    def test_watcher_records_contention_and_stops_on_file_or_sample_limit(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            output = root / "during.json"
            stop = root / "done"
            command = ["watch", "--stop-file", stop, "--max-seconds", "2"]
            code, receipt, _, scans = self.invoke(command, output, [self.sample(95), self.sample(94)], [{"pid": 456}])
            self.assertEqual(code, 1)
            self.assertEqual(receipt["phase"], "during")
            self.assertTrue(receipt["contaminated"])
            self.assertFalse(receipt["stopped_by_file"])
            self.assertIn("reached max_seconds=2 without stop file", "; ".join(receipt["contamination_reasons"]))
            self.assertEqual(receipt["summary"]["sample_count"], 2)
            self.assertEqual(receipt["competing_events"][0]["processes"], [{"pid": 456}])
            self.assertEqual(len(scans), 1)

            stop.touch()
            code, receipt, _, scans = self.invoke(command, output, [], [])
            self.assertEqual(code, 0)
            self.assertFalse(receipt["contaminated"])
            self.assertTrue(receipt["stopped_by_file"])
            self.assertEqual(receipt["summary"]["sample_count"], 0)
            self.assertEqual(scans, [])
