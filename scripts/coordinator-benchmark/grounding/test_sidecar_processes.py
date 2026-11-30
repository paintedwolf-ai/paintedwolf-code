"""Exercise sidecar ownership against a controlled process table."""

import signal
import subprocess
import unittest
from unittest.mock import call, patch

from grounding import sidecar_processes as processes


class SidecarProcessTests(unittest.TestCase):
    started = "Thu Jan  1 03:04:05 2026"
    argv = ["/fixture/engine", "serve", "--database", "/fixture/campaign.db"]

    def process(self, pid, parent, command):
        return processes.ProcessIdentity(pid, parent, self.started, command)

    def test_find_engine_and_only_its_owned_helpers(self):
        launcher = self.process(10, 1, "/fixture/debugger")
        bridge = self.process(11, 10, "/fixture/debugserver --listen")
        engine = self.process(12, 11, " ".join(self.argv))
        reaper = self.process(13, 12, "/fixture/engine internal-process-reaper")
        observer = self.process(14, 12, "/usr/bin/log stream processID == 12 AND messageType == 1")
        foreign = self.process(15, 1, engine.command)
        innocent_child = self.process(16, engine.pid, "/fixture/interactive-command")
        wrong_observer = self.process(17, engine.pid, "/usr/bin/log stream processID == 15 AND messageType == 1")
        table = {p.pid: p for p in (launcher, bridge, engine, reaper, observer, foreign, innocent_child, wrong_observer)}

        with patch.object(processes, "_processes", return_value=table):
            self.assertEqual(processes.sidecar_tree(launcher.pid, self.argv, None), (
                engine, [reaper, observer, bridge],
            ))
            self.assertEqual(processes.sidecar_tree(1000, self.argv, None), (None, []))

    def test_accept_reparented_debugger_receipt_and_refuse_ambiguous_claim(self):
        launcher = self.process(10, 1, "/fixture/debugger")
        engine = self.process(11, 1, " ".join(self.argv))
        second = self.process(12, launcher.pid, engine.command)
        with patch.object(processes, "_processes", return_value={10: launcher, 11: engine, 12: second}):
            self.assertEqual(processes.sidecar_tree(10, self.argv, 11), (None, []))
        with patch.object(processes, "_processes", return_value={11: engine}):
            self.assertEqual(processes.sidecar_tree(10, self.argv, 11), (engine, []))

    def test_signal_refuses_reused_identity_and_handles_exit_during_signal(self):
        engine = self.process(11, 1, " ".join(self.argv))
        former = processes.ProcessIdentity(engine.pid, engine.parent, "Wed Dec 31 03:04:05 2025", engine.command)
        with (
            patch.object(processes, "_processes", return_value={engine.pid: engine}),
            patch.object(processes.os, "kill", side_effect=ProcessLookupError) as kill,
        ):
            processes.signal_owned(former, signal.SIGTERM)
            kill.assert_not_called()
            processes.signal_owned(engine, signal.SIGTERM)
            kill.assert_called_once_with(engine.pid, signal.SIGTERM)

    def test_reaping_stops_after_identity_disappears_without_waiting_for_deadline(self):
        engine = self.process(11, 1, " ".join(self.argv))
        with (
            patch.object(processes, "_processes", side_effect=[{engine.pid: engine}, {}]),
            patch.object(processes.time, "monotonic", side_effect=[10.0, 10.0]),
            patch.object(processes.time, "sleep") as sleep,
        ):
            self.assertEqual(processes._wait_for_exit([engine], 2), [])
            sleep.assert_called_once()

    def test_reaping_escalates_only_surviving_processes(self):
        engine = self.process(11, 1, " ".join(self.argv))
        reaper = self.process(12, 11, "/fixture/engine internal-process-reaper")
        with (
            patch.object(processes, "_wait_for_exit", side_effect=[[engine, reaper], [reaper], []]),
            patch.object(processes, "signal_owned") as send,
        ):
            processes.stop_owned([engine, reaper], wait_first=True)
        self.assertEqual(send.call_args_list, [
            call(engine, signal.SIGTERM), call(reaper, signal.SIGTERM), call(reaper, signal.SIGKILL),
        ])

    def test_reaping_reports_a_process_that_survives_kill(self):
        engine = self.process(11, 1, " ".join(self.argv))
        with (
            patch.object(processes, "_wait_for_exit", return_value=[engine]),
            patch.object(processes, "signal_owned") as send,
        ):
            with self.assertRaises(RuntimeError):
                processes.stop_owned([engine])
        self.assertEqual(send.call_args_list, [call(engine, signal.SIGTERM), call(engine, signal.SIGKILL)])

    def test_process_snapshot_parses_identity_and_distinguishes_missing_pid_from_error(self):
        command = " ".join(self.argv)
        valid = subprocess.CompletedProcess([], 0, f"   12  11 {self.started} {command}\ninvalid row\n", "")
        missing = subprocess.CompletedProcess([], 1, "", "")
        trouble = subprocess.CompletedProcess([], 1, "", "could not inspect process table")
        with patch.object(processes.subprocess, "run", side_effect=[valid, missing, trouble]) as run:
            self.assertEqual(processes._processes(), {12: self.process(12, 11, command)})
            self.assertEqual(processes._processes(12), {})
            self.assertIn("-p", run.call_args.args[0])
            with self.assertRaises(RuntimeError):
                processes._processes(12)
