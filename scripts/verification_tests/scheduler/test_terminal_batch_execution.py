"""Terminal settlement at real batch and source capture boundaries."""

import json
import os
from pathlib import Path
import signal
import sys
import unittest
from unittest.mock import patch

import verification_batch as batch
from verification_lifecycle import cancel
import verification_lifecycle.custody as custody
from verification_lifecycle.completion import Publisher, Witness, recovered_outcome, sealed_receipt
from verification_tests import support
if os.name != "nt":
    from verification_tests.scheduler.high_fd import dup_high_fd
from verification_tests.scheduler.test_terminal_settlement_execution import TerminalFixture


class CaptureBoundaryTests(TerminalFixture):
    def test_capture_descendant_is_settled_before_the_commit_is_used(self):
        cap = self.capability("lease")
        source = self.root / "source"
        scripts = source / "scripts"
        scripts.mkdir(parents=True)
        ready, stop = self.root / "capture-holder", self.root / "capture-stop"
        self.addCleanup(stop.touch)
        descendant = ("import os,time\nfrom pathlib import Path\n"
                      f"Path({str(ready)!r}).write_text(str(os.getpid()))\n"
                      f"while not Path({str(stop)!r}).exists(): time.sleep(.01)\n")
        capture = ("import os,subprocess,sys,time\nfrom pathlib import Path\n"
                   "fd=int(os.environ['PW_TEST_EXECUTION_FD'])\n"
                   f"subprocess.Popen([sys.executable,'-c',{descendant!r}],pass_fds=(fd,),"
                   "start_new_session=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)\n"
                   f"while not Path({str(ready)!r}).exists(): time.sleep(.01)\n"
                   f"print({'b' * 40!r})\n")
        (scripts / "capture.py").write_text(capture)
        (scripts / "repo-snapshot-lock.sh").write_text('#!/bin/bash\nshift 2\nexec "$@"\n')
        (scripts / "test-source-snapshot.sh").write_text(f'#!/bin/bash\nexec {sys.executable} scripts/capture.py\n')
        cap.entry.update(source=str(source), members=[cap.entry["ticket"]], phase="capture")
        cap.write()
        directory = self.root / "capture-output"
        directory.mkdir()
        # FD200 belongs to the outer managed test. Only the separately spawned
        # real batch supervisor owns/restores that reserved number.
        with patch.dict(os.environ, PW_TEST_EXECUTION_FD=str(cap.file.fileno())), \
                patch.object(batch, "restore_batch_descriptor"):
            code, commit = batch.capture_source(self.queue, directory, cap)
        self.assertEqual((code, commit), (0, "b" * 40))
        pid = int(ready.read_text())
        info = cap.path.stat()
        self.assertFalse(custody.holds(pid, cap.path, (info.st_dev, info.st_ino)))
        self.assertEqual(cap.entry["terminal_settlement"]["state"], "settled")

    def test_cleanup_preserves_only_exact_sealed_pass_and_actual_failure_evidence(self):
        directory = self.root / "receipts"
        directory.mkdir()
        requests = [{"ticket": name} for name in ["sealed", "forged", "modified", "failed", "cancelled"]]
        witness = Witness(directory)
        self.addCleanup(witness.close)
        # The executor receives the write capability; result files do not possess it.
        descriptor = os.dup(witness.writer)
        with patch.dict(os.environ, PW_TEST_COMPLETION_FD=str(descriptor)):
            publisher = Publisher("source")
        witness.launched("source")
        evidence = [{"results": {"fixture": {"status": "passed"}}}]
        for request in requests:
            receipt = {"request": request["ticket"], "source_commit": "source", "exit_code": 0,
                       "status": request["ticket"] if request["ticket"] in {"failed", "cancelled"} else "passed",
                       "evidence": evidence}
            if request["ticket"] in {"sealed", "modified"}:
                publisher.receipt(receipt)
            if request["ticket"] == "modified":
                receipt["source_tree"] = "replacement"
            (directory / (request["ticket"] + ".json")).write_text(json.dumps(receipt))
        publisher.file.close()  # Simulate executor death before its final completion fact.
        witness.drain()
        self.assertFalse(witness.completed(0), "wrapper success fabricated executor completion")
        for request in requests:
            receipt = json.loads((directory / (request["ticket"] + ".json")).read_text())
            self.assertEqual(sealed_receipt(directory, receipt), request["ticket"] == "sealed")
        # Crash recovery uses the supervisor's durable seals, not an in-memory executor.
        batch.unverify_cleanup(directory, requests)
        for name in ["forged", "modified"]:
            changed = json.loads((directory / (name + ".json")).read_text())
            self.assertEqual((changed["status"], changed["exit_code"]), ("unverified", 2))
            self.assertEqual(changed["evidence"], evidence)
        self.assertEqual(json.loads((directory / "sealed.json").read_text())["status"], "passed")
        self.assertEqual(json.loads((directory / "failed.json").read_text())["status"], "failed")
        self.assertEqual(json.loads((directory / "cancelled.json").read_text())["status"], "cancelled")

    def test_inherited_custody_keeps_only_named_descriptors_the_process_holds(self):
        held = self.capability("lease")
        # A high descriptor below RLIMIT_NOFILE, above normal open descriptors so nothing reuses it once closed.
        closed = dup_high_fd(held.file.fileno(), preferred=400)
        os.close(closed)
        environment = {"PW_TEST_EXECUTION_FD": str(held.file.fileno()), "PW_TEST_RESOURCE_FD": str(closed),
                       "PW_SOURCE_SNAPSHOT_COMMIT": "c" * 40}
        custody = batch.inherited_custody(environment)
        self.assertIn(held.file.fileno(), custody)
        self.assertNotIn(closed, custody)
        self.assertEqual(batch.child_options(custody), {"start_new_session": True, "pass_fds": custody})

    def test_executor_failure_can_complete_but_stage_children_do_not_inherit_the_witness(self):
        held = self.capability("lease")
        witness = Witness()
        self.addCleanup(witness.close)
        descriptor = dup_high_fd(witness.writer, preferred=400) if os.name != "nt" else os.dup(witness.writer)
        env = {"PW_TEST_EXECUTION_FD": str(held.file.fileno()), "PW_TEST_COMPLETION_FD": str(descriptor)}
        with patch.dict(os.environ, env, clear=True):
            publisher = Publisher("source")
            self.addCleanup(lambda: publisher.file and not publisher.file.closed and publisher.file.close())
            self.assertNotIn("PW_TEST_COMPLETION_FD", os.environ)
            witness_fd = publisher.file.fileno()
            self.assertFalse(os.get_inheritable(witness_fd))
            custody_fds = batch.inherited_custody(os.environ)
            if os.name != "nt":
                self.assertIn(held.file.fileno(), custody_fds)
                self.assertNotIn(witness_fd, custody_fds)
                witness_stat = os.fstat(witness_fd)
                witness_id = (witness_stat.st_dev, witness_stat.st_ino)
                for fd in custody_fds:
                    fd_stat = os.fstat(fd)
                    self.assertNotEqual((fd_stat.st_dev, fd_stat.st_ino), witness_id)
        witness.launched("source")
        publisher.finish(1)
        witness.drain()
        self.assertTrue(witness.completed(1))
        self.assertFalse(witness.completed(0))

    def test_dead_observer_does_not_interrupt_the_live_executors_completed_work(self):
        directory = self.root / "continuation"
        directory.mkdir()
        witness = Witness()
        descriptor = os.dup(witness.writer)
        with patch.dict(os.environ, PW_TEST_COMPLETION_FD=str(descriptor)):
            publisher = Publisher("source", directory)
        witness.close()  # The original batch supervisor crashed.
        receipt = {"request": "request", "status": "passed", "exit_code": 0, "source_commit": "source"}
        (directory / "request.json").write_text(json.dumps(receipt))
        publisher.receipt(receipt)
        self.assertTrue(publisher.observer_lost)
        self.assertTrue(sealed_receipt(directory, receipt))
        requests = [{"ticket": "request"}]
        self.assertEqual(recovered_outcome(directory, requests)["status"], "unverified")
        (directory / "summary.json").write_text(json.dumps({"requests": 1, "source_commit": "source"}))
        publisher.finish(0)
        self.assertEqual(recovered_outcome(directory, requests), {"status": "completed", "exit_code": 0})
        receipt["source_commit"] = "replacement"
        (directory / "request.json").write_text(json.dumps(receipt))
        self.assertEqual(recovered_outcome(directory, requests)["status"], "unverified")

    def test_observer_death_between_pipe_publication_and_seal_persistence_recovers_exact_fact(self):
        directory = self.root / "publication-race"
        directory.mkdir()
        witness = Witness()
        with patch.dict(os.environ, PW_TEST_COMPLETION_FD=str(os.dup(witness.writer))):
            publisher = Publisher("source", directory)
        receipt = {"request": "request", "status": "passed", "source_commit": "source"}
        publisher.receipt(receipt)
        self.assertFalse(sealed_receipt(directory, receipt))
        witness.close()  # No durable receipt seal was persisted by the observer.
        publisher.finish(0)
        self.assertTrue(publisher.observer_lost)
        self.assertTrue(sealed_receipt(directory, receipt))

    def test_cleanup_diagnostic_does_not_add_public_cancel_permission(self):
        entry = {"ticket": "fixture", "kind": "invocation", "state": "running", "name": "fixture",
                 "health": {"state": "cleanup_blocked"}}
        status = {"runs": [entry], "operations": []}
        self.assertIsNotNone(cancel.refusal(status, entry, False))
        self.assertIsNone(cancel.refusal(status, entry, True))


@unittest.skipIf(os.name == "nt", "requires inherited POSIX capability locks")
class BatchTerminalIntegrationTests(support.BatchFixture):
    def test_interrupted_capture_owner_preserves_escaped_holder_and_admission(self):
        ready, stop = self.root / "capture-holder", self.root / "capture-stop"
        self.addCleanup(stop.touch)
        descendant = ("import os,time\nfrom pathlib import Path\n"
                      f"Path({str(ready)!r}).write_text(str(os.getpid()))\n"
                      f"while not Path({str(stop)!r}).exists(): os.kill({os.getpid()},0); time.sleep(.01)\n")
        producer = ("import os,subprocess,sys,time\nfrom pathlib import Path\n"
                    "fd=int(os.environ['PW_TEST_EXECUTION_FD'])\n"
                    f"subprocess.Popen([sys.executable,'-c',{descendant!r}],pass_fds=(fd,),start_new_session=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)\n"
                    "while True: time.sleep(.01)\n")
        (self.scripts / "capture-producer.py").write_text(producer)
        capture = self.scripts / "test-source-snapshot.sh"
        original = capture.read_text()
        marker = "  capture)\n    capture_commit"
        self.assertEqual(original.count(marker), 1)
        capture.write_text(original.replace(marker, "  capture)\n    python3 scripts/capture-producer.py"))
        request = self.start("build")
        self.queued(1)
        self.queue.resume()
        self.await_condition(ready.exists)
        active = next(e for e in self.queue.status()["runs"] if e.get("kind") == "batch")
        self.assertEqual(active["phase"], "capture")
        os.kill(active["pid"], signal.SIGTERM)
        self.collect(request, 2)
        lease = self.queue.root / (active["ticket"] + ".lease")
        info = lease.stat()
        self.assertTrue(custody.holds(int(ready.read_text()), lease, (info.st_dev, info.st_ino)))
        self.await_condition(lambda: any(e["ticket"] == active["ticket"]
                             and e.get("health", {}).get("state") == "supervision_lost"
                             for e in batch.status_details(self.queue)["runs"]))
        status = batch.status_details(self.queue)
        retained = next(e for e in status["runs"] if e["ticket"] == active["ticket"])
        self.assertEqual(retained["health"]["state"], "supervision_lost")
        self.assertEqual(status["capacity"]["reserved"], 1)
        self.assertEqual(self.records(), [], "uncaptured source was executed")
        stop.touch()
        self.await_condition(lambda: not self.queue.status()["runs"])

    def test_settled_request_survives_later_executor_crash_with_orphan_custody(self):
        self.catalog["resources"].update({
            "build": {"locks": ["build"], "workers": 1},
            "lint": {"locks": ["lint"], "workers": 1}})
        self.save_catalog()
        tool = self.repo / "task"
        original = tool.read_text()
        marker = "if pathlib.Path(os.environ['FIXTURE_HOLD']).exists():"
        self.assertEqual(original.count(marker), 1)
        tool.write_text(original.replace(marker, "if name == 'lint' and pathlib.Path(os.environ['FIXTURE_HOLD']).exists():"))
        self.hold.touch()
        first, second = self.start("build"), self.start("lint")
        self.queued(2)
        self.queue.resume()
        self.await_condition(lambda: len(self.records()) == 2)
        self.collect(first)
        active = next(e for e in self.queue.status()["runs"] if e.get("kind") == "batch")
        progress = self.await_progress(active)
        os.kill(progress["executor_pid"], signal.SIGKILL)
        self.collect(second, 2)
        self.assertEqual(sorted(r["status"] for r in self.receipts()), ["passed", "unverified"])
        status = self.queue.status()
        self.assertEqual(status["capacity"]["reserved"], 1)
        self.assertTrue((Path(next(r for r in self.records() if r["name"] == "lint")["cwd"]) / "source.txt").is_file())
        self.release.touch()

    def await_progress(self, active):
        path = Path(active["directory"]) / "progress.json"
        self.await_condition(path.exists)
        return json.loads(path.read_text())

    def batch_escape_case(self, resource):
        ready, parent_exit, stop = self.root / "holder", self.root / "producer-exit", self.root / "stop"
        descendant = ("import os,time\nfrom pathlib import Path\n"
                      f"Path({str(ready)!r}).write_text(str(os.getpid()))\n"
                      f"while not Path({str(stop)!r}).exists(): time.sleep(.01)\n")
        self.addCleanup(stop.touch)
        self.addCleanup(parent_exit.touch)
        tool = self.repo / "task"
        original = tool.read_text()
        reached = "if pathlib.Path(os.environ['FIXTURE_HOLD']).exists():"
        keys = ("PW_TEST_EXECUTION_FD", "PW_TEST_RESOURCE_FD") if resource else ("PW_TEST_EXECUTION_FD",)
        fork = ("if name == 'build':\n"
                f" fds=tuple(int(os.environ[key]) for key in {keys!r})\n"
                f" subprocess.Popen([sys.executable,'-c',{descendant!r}],pass_fds=fds,start_new_session=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)\n"
                f" while not pathlib.Path({str(ready)!r}).exists(): time.sleep(.01)\n"
                f" while not pathlib.Path({str(parent_exit)!r}).exists(): time.sleep(.01)\n")
        self.assertEqual(original.count(reached), 1)
        tool.write_text(original.replace(reached, fork + reached))
        first = self.start("build")
        self.queued(1)
        self.queue.resume()
        self.await_condition(ready.exists)
        second = self.start("lint")
        self.queued(2)
        self.assertIsNone(second.poll(), "conflicting work entered before its predecessor settled")
        parent_exit.touch()
        self.collect(first)
        self.collect(second)
        self.assertCountEqual([r["name"] for r in self.records()], ["build", "lint"])
        self.assertEqual([r["status"] for r in self.receipts()], ["passed", "passed"])
        self.assertEqual(self.queue.status()["operations"], [])
        self.assertEqual(self.queue.status()["runs"], [])

    def test_finished_stage_settles_escaped_child_and_admits_conflicting_successor(self):
        self.batch_escape_case(True)

    def test_final_batch_settles_a_helper_that_retains_only_the_batch_lease(self):
        self.batch_escape_case(False)

    def blocked_shared_case(self, crash_after_settle):
        ready, stop = self.root / "shared-holder", self.root / "shared-stop"
        self.addCleanup(stop.touch)
        descendant = ("import os,time\nfrom pathlib import Path\n"
                      f"Path({str(ready)!r}).write_text(str(os.getpid()))\n"
                      f"while not Path({str(stop)!r}).exists(): time.sleep(.01)\n")
        tool = self.repo / "task"
        original = tool.read_text()
        marker = "if pathlib.Path(os.environ['FIXTURE_HOLD']).exists():"
        self.assertEqual(original.count(marker), 1)
        fork = ("if name == 'build':\n"
                " fds=(int(os.environ['PW_TEST_EXECUTION_FD']),7,8)\n"
                f" subprocess.Popen([sys.executable,'-c',{descendant!r}],pass_fds=fds,start_new_session=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)\n"
                f" while not pathlib.Path({str(ready)!r}).exists(): time.sleep(.01)\n")
        tool.write_text(original.replace(marker, fork + marker))
        owner = self.scripts / "verification_lifecycle/custody.py"
        owner.write_text(owner.read_text() + "\ndef lease_holders(path):\n    raise PermissionError('fixture inspection refusal')\n")
        observer = self.root / "recovery-observations"
        scheduler = self.scripts / "verification_batch.py"
        scheduler.write_text(scheduler.read_text() + (
            "\n_original_recover = recover_abandoned\n"
            "def recover_abandoned(entry):\n"
            "    _original_recover(entry)\n"
            "    if entry.get('kind') == 'batch':\n"
            "        value = read_optional(Path(entry['directory']) / 'finished.json')\n"
            "        if value is not None:\n"
            f"            with open({str(observer)!r}, 'a') as stream: stream.write(json.dumps(value) + '\\n')\n"))
        if crash_after_settle:
            owner = self.scripts / "verification_lifecycle/terminal.py"
            owner.write_text(owner.read_text() + (
                "\n_original_finish = TerminalSettlement.finish\n"
                "def finish(self, on_blocked=None):\n"
                "    result = _original_finish(self, on_blocked)\n"
                "    if result and self.capability.entry.get('kind') == 'batch':\n"
                "        os.kill(os.getpid(), signal.SIGKILL)\n"
                "    return result\n"
                "TerminalSettlement.finish = finish\n"))
        self.queue.resume()
        request = self.start("build")
        self.await_condition(ready.exists)
        def blocked():
            return any(e.get("terminal_settlement", {}).get("state") == "blocked"
                       for e in self.queue.status()["runs"] if e.get("kind") == "batch")
        self.await_condition(blocked)
        self.assertIsNone(request.poll(), "final shared custody was released as a pass")
        active = next(e for e in self.queue.status()["runs"] if e.get("kind") == "batch")
        directory = Path(active["directory"])
        source = Path(self.records()[0]["cwd"])
        self.assertTrue((source / "source.txt").is_file())
        self.assertTrue(self.queue.status()["operations"], "cleanup dropped its admission guard")
        pid = int(ready.read_text())
        source_lease = Path(str(source) + ".lock")
        info = source_lease.stat()
        self.assertTrue(custody.holds(pid, source_lease, (info.st_dev, info.st_ino)))
        self.assertEqual(self.receipts()[0]["status"], "passed", "completed stage facts were erased")
        stop.touch()
        self.collect(request, 2)
        final = json.loads((directory / "finished.json").read_text())
        self.assertEqual((final["status"], final["exit_code"]), ("unverified", 2))
        self.assertEqual(self.receipts()[0]["status"], "passed")
        self.assertEqual(self.queue.status()["runs"], [])
        if not crash_after_settle:
            self.assertTrue(observer.exists(), "empty-custody recovery was not observed")
            self.assertTrue(all(json.loads(line)["status"] == "unverified"
                                for line in observer.read_text().splitlines()), "recovery published a transient pass")

    def test_blocked_final_shared_only_holder_retains_custody_and_returns_unverified(self):
        self.blocked_shared_case(False)

    def test_supervisor_crash_after_tainted_settlement_preserves_unverified_batch(self):
        self.blocked_shared_case(True)

    def invocation_case(self, code):
        ready, parent_exit, stop = self.root / "invocation-holder", self.root / "invocation-exit", self.root / "invocation-stop"
        descendant = ("import os,time\nfrom pathlib import Path\n"
                      f"Path({str(ready)!r}).write_text(str(os.getpid()))\n"
                      f"while not Path({str(stop)!r}).exists(): time.sleep(.01)\n")
        self.addCleanup(stop.touch)
        self.addCleanup(parent_exit.touch)
        tool = self.repo / "task"
        original = tool.read_text()
        reached = "if pathlib.Path(os.environ['FIXTURE_HOLD']).exists():"
        fork = ("if name == 'test:exclusive':\n"
                " fds=tuple(int(os.environ[key]) for key in ('PW_TEST_EXECUTION_FD','PW_TEST_RESOURCE_FD'))\n"
                f" subprocess.Popen([sys.executable,'-c',{descendant!r}],pass_fds=fds,start_new_session=True,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)\n"
                f" while not pathlib.Path({str(ready)!r}).exists(): time.sleep(.01)\n"
                f" while not pathlib.Path({str(parent_exit)!r}).exists(): time.sleep(.01)\n")
        self.assertEqual(original.count(reached), 1)
        tool.write_text(original.replace(reached, fork + reached))
        self.queue.resume()
        first = self.start("test:exclusive", env={**self.env, "FIXTURE_FAIL": "test:exclusive" if code else ""})
        self.await_condition(ready.exists)
        second = self.start("lint")
        self.queued(1)
        self.assertIsNone(second.poll(), "conflicting work overlapped the admitted invocation")
        parent_exit.touch()
        self.collect(first, code)
        self.collect(second)
        self.assertEqual([r["name"] for r in self.records()], ["test:exclusive", "lint"])
        self.assertEqual(self.queue.status()["operations"], [])
        self.assertEqual(self.queue.status()["runs"], [])

    def test_successful_invocation_settles_escaped_descendants(self):
        self.invocation_case(0)

    def test_failed_invocation_settles_escaped_descendants_without_hiding_failure(self):
        self.invocation_case(1)
