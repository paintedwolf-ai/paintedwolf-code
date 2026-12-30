"""Advisory queue observations: backlog, runtime history, and superseded source; completed-stage
evidence separates admission wait from execution history, which keeps only passing whole-target
runs."""

import contextlib
from contextlib import nullcontext
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import verification_advisories as advisories
import verification_execute as execution
import verification_history as history
from verification_plan import expand
from verification_state import read_state


NOW = 1_000_000.0
EXCLUSIVE = {"kind": "invocation", "admission": {"locks": ["*"], "shared_locks": [], "workers": 6}}


def run(ticket, name, state, **fields):
    entry = {"ticket": ticket, "name": name, "state": state, "kind": "request"}
    entry.update(fields)
    return entry


def batch(ticket, members, directory=None, **fields):
    entry = {"ticket": ticket, "name": "verification batch", "state": "running", "kind": "batch",
             "members": members, "source": "/checkout", "started_at": NOW - 60}
    if directory:
        entry["directory"] = str(directory)
    entry.update(fields)
    return entry


class AdvisoryTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.queue = SimpleNamespace(root=self.root, history=self.root, locked=contextlib.nullcontext)
        advisories._announced.clear()

    def status(self, runs=(), operations=(), **fields):
        value = {"runs": list(runs), "operations": list(operations), "paused": None,
                 "capacity": {"workers": 6, "reserved": 6, "available": 0}}
        value.update(fields)
        return value

    def observe(self, status):
        with patch.object(advisories, "source_stamp", return_value=None):
            return advisories.observe(self.queue, status, now=NOW)

    def codes(self, entry):
        return [item["code"] for item in entry.get("advisories", [])]

    def test_ages_are_rendered_so_reading_the_queue_is_not_arithmetic(self):
        active = run("a", "test:integration", "running", started_at=NOW - 3600, queued_at=NOW - 7200)
        waiting = run("b", "check-fast", "queued", queued_at=NOW - 1800)
        status = self.observe(self.status([active, waiting]))
        self.assertEqual(active["elapsed_seconds"], 3600.0)
        self.assertNotIn("waited_seconds", active)
        self.assertEqual(waiting["waited_seconds"], 1800.0)
        self.assertIn("22 min", advisories.duration_text(1300))
        self.assertEqual(status["summary"],
                         "6 of 6 workers reserved; 1 running; 1 waiting; oldest queued 30 min ago")

    def test_requests_a_running_batch_serves_are_not_counted_as_waiting(self):
        served = run("member", "test:digest", "queued", queued_at=NOW - 7200)
        waiting = run("other", "check-fast", "queued", queued_at=NOW - 60)
        status = self.observe(self.status([batch("b-batch", ["member"]), served, waiting]))
        self.assertEqual(status["advisories"], [])
        self.assertNotIn("waited_seconds", served)
        self.assertEqual(waiting["waited_seconds"], 60.0)

    def test_sustained_backlog_is_reported_with_its_oldest_wait(self):
        waiting = [run(str(index), "check-fast", "queued", queued_at=NOW - 600 * (index + 1))
                   for index in range(3)]
        status = self.observe(self.status(waiting))
        advisory = status["advisories"][0]
        self.assertEqual(advisory["code"], "queue_backlog")
        self.assertEqual(advisory["waiting"], 3)
        self.assertEqual(advisory["oldest_wait_seconds"], 1800.0)
        self.assertIn("the oldest for 30 min", advisory["summary"])
        self.assertEqual(advisory["action"], "none")

    def test_a_short_queue_is_not_a_backlog(self):
        fresh = run("a", "check-fast", "queued", queued_at=NOW - advisories.BLOCKED_SECONDS + 1)
        self.assertEqual(self.observe(self.status([fresh]))["advisories"], [])

    def test_a_pause_is_named_as_the_reason_nothing_starts(self):
        waiting = run("a", "check-fast", "queued", queued_at=NOW - 3600)
        status = self.observe(self.status([waiting], paused={"reason": "Host in use"}))
        self.assertEqual(status["advisories"][0]["code"], "paused_backlog")
        self.assertIn("Host in use", status["advisories"][0]["summary"])

    def test_only_an_exclusive_run_is_named_as_holding_the_queue(self):
        exclusive = run("a", "test:integration", "running", started_at=NOW - 4000, workers=6, **EXCLUSIVE)
        waiting = run("b", "check-fast", "queued", queued_at=NOW - 3600)
        self.observe(self.status([exclusive, waiting]))
        self.assertEqual(self.codes(exclusive), ["holding_queue"])
        summary = exclusive["advisories"][0]["summary"]
        self.assertIn("holding exclusive admission for 67 min", summary)
        self.assertIn("1 request cannot start", summary)

        shared = batch("c-batch", [], started_at=NOW - 4000)
        other = run("d", "check-fast", "queued", queued_at=NOW - 3600)
        self.observe(self.status([shared, other]))
        self.assertEqual(self.codes(shared), [])

        declared = run("e", "build:lycaon-dev", "running", started_at=NOW - 4000, kind="invocation",
                       admission={"locks": ["dev-engine"], "shared_locks": [], "workers": 3})
        self.observe(self.status([declared, run("f", "check-fast", "queued", queued_at=NOW - 3600)]))
        self.assertEqual(self.codes(declared), [])

    def test_holding_is_not_claimed_while_the_queue_moves(self):
        exclusive = run("a", "test:integration", "running", started_at=NOW - 4000, workers=6, **EXCLUSIVE)
        waiting = run("b", "check-fast", "queued", queued_at=NOW - 60)
        self.observe(self.status([exclusive, waiting]))
        self.assertEqual(self.codes(exclusive), [])

    def test_a_fresh_holder_is_not_blamed_for_waits_earlier_runs_caused(self):
        fresh = run("a", "upgrade:corpus:boot", "running", started_at=NOW - 27, workers=6, **EXCLUSIVE)
        waiting = run("b", "check-fast", "queued", queued_at=NOW - 1620)
        status = self.observe(self.status([fresh, waiting]))
        self.assertEqual(self.codes(fresh), [])
        self.assertEqual(status["advisories"][0]["code"], "queue_backlog")

    def test_runtime_history_needs_samples_a_floor_and_a_multiple(self):
        for _ in range(history.MIN_SAMPLES - 1):
            history.record_duration(self.queue, ["test:short"], 120)
        entry = run("a", "test:short", "running", started_at=NOW - 3600)
        self.observe(self.status([entry]))
        self.assertEqual(self.codes(entry), [], "a baseline needs enough completed runs")

        history.record_duration(self.queue, ["test:short"], 120)
        brief = run("b", "test:short", "running", started_at=NOW - advisories.RUNTIME_FLOOR_SECONDS + 1)
        self.observe(self.status([brief]))
        self.assertEqual(self.codes(brief), [], "a short absolute runtime is not remarkable")

        slow = run("c", "test:short", "running", started_at=NOW - 3600)
        self.observe(self.status([slow]))
        advisory = slow["advisories"][0]
        self.assertEqual(advisory["code"], "runtime_exceeds_history")
        self.assertEqual(advisory["typical_seconds"], 120.0)
        self.assertEqual(advisory["samples"], history.MIN_SAMPLES)
        self.assertIn("running 60 min", advisory["summary"])

    def test_a_run_within_its_usual_range_is_quiet(self):
        for seconds in (1800, 2000, 2200):
            history.record_duration(self.queue, ["check"], seconds)
        entry = run("a", "check", "running", started_at=NOW - 3000)
        self.observe(self.status([entry]))
        self.assertEqual(self.codes(entry), [])

    def test_history_is_bounded_in_samples_and_in_names(self):
        for index in range(history.HISTORY_LIMIT + 5):
            history.record_duration(self.queue, ["test:short"], index + 1)
        recorded = history.read_history(self.queue)
        self.assertEqual(len(history.samples(recorded, "test:short")), history.HISTORY_LIMIT)
        self.assertEqual(history.samples(recorded, "test:short")[-1], history.HISTORY_LIMIT + 5)
        for index in range(history.HISTORY_NAMES + 4):
            history.record_duration(self.queue, [f"target-{index}"], 10)
        self.assertLessEqual(len(history.read_history(self.queue)), history.HISTORY_NAMES)

    def test_implausible_durations_never_become_a_baseline(self):
        for seconds in (-1, 86400, "slow", None):
            history.record_duration(self.queue, ["test:short"], seconds)
        history.record_duration(self.queue, [], 10)
        self.assertEqual(history.read_history(self.queue), {})

    def test_a_batch_reports_when_the_checkout_moved_past_its_capture(self):
        directory = self.root / "batch"
        directory.mkdir()
        (directory / "source.json").write_text(json.dumps({"source_stamp": "captured"}))
        entry = batch("b-batch", ["member"], directory)
        with patch.object(advisories, "source_stamp", return_value="live"):
            advisories.observe(self.queue, self.status([entry]), now=NOW)
        self.assertEqual(self.codes(entry), ["source_superseded"])
        self.assertIn("will not cover the current tree", entry["advisories"][0]["summary"])

    def test_an_unchanged_or_unreadable_checkout_makes_no_claim(self):
        directory = self.root / "batch"
        directory.mkdir()
        entry = batch("b-batch", ["member"], directory)
        for captured, live in (("captured", "captured"), (None, "live"), ("captured", None)):
            with self.subTest(captured=captured, live=live):
                entry.pop("advisories", None)
                (directory / "source.json").write_text(json.dumps({"source_stamp": captured}))
                with patch.object(advisories, "source_stamp", return_value=live):
                    advisories.observe(self.queue, self.status([entry]), now=NOW)
                self.assertEqual(self.codes(entry), [])

    def test_one_host_wide_source_sample_serves_every_observer(self):
        with patch.object(advisories, "source_stamp", return_value="live") as stamp:
            for _ in range(4):
                advisories.observed_stamps(self.queue, ["/checkout"], NOW)
            self.assertEqual(stamp.call_count, 1)
            advisories.observed_stamps(self.queue, ["/checkout"], NOW + advisories.STAMP_SECONDS)
            self.assertEqual(stamp.call_count, 2)

    def test_stale_checkout_samples_are_dropped(self):
        with patch.object(advisories, "source_stamp", return_value="live"):
            advisories.observed_stamps(self.queue, ["/gone"], NOW)
            advisories.observed_stamps(self.queue, ["/checkout"], NOW + advisories.STAMP_RETAIN_SECONDS + 1)
        self.assertEqual(list(read_state(self.root / "source-stamps.json")), ["/checkout"])

    def test_source_stamp_changes_on_second_edit_of_modified_file(self):
        import subprocess
        repo = self.root / "repo"
        repo.mkdir()
        git = ["git", "-C", str(repo)]
        subprocess.run([*git, "init", "-q"], check=True)
        subprocess.run([*git, "config", "user.name", "Test"], check=True)
        subprocess.run([*git, "config", "user.email", "test@example.com"], check=True)
        tracked = repo / "tracked.txt"
        tracked.write_text("v0\n")
        subprocess.run([*git, "add", "tracked.txt"], check=True)
        subprocess.run([*git, "commit", "-q", "-m", "init"], check=True)

        tracked.write_text("v1\n")
        first = advisories.source_stamp(repo)
        tracked.write_text("v2\n")
        second = advisories.source_stamp(repo)
        self.assertIsNotNone(first)
        self.assertIsNotNone(second)
        self.assertNotEqual(first, second)

    def test_source_stamp_changes_on_second_edit_inside_new_untracked_directory(self):
        import subprocess
        repo = self.root / "repo-untracked"
        repo.mkdir()
        git = ["git", "-C", str(repo)]
        subprocess.run([*git, "init", "-q"], check=True)
        subprocess.run([*git, "config", "user.name", "Test"], check=True)
        subprocess.run([*git, "config", "user.email", "test@example.com"], check=True)
        (repo / "tracked.txt").write_text("init\n")
        subprocess.run([*git, "add", "tracked.txt"], check=True)
        subprocess.run([*git, "commit", "-q", "-m", "init"], check=True)

        nested_dir = repo / "newdir"
        nested_dir.mkdir()
        nested_file = nested_dir / "draft.txt"
        nested_file.write_text("v1\n")
        first = advisories.source_stamp(repo)
        nested_file.write_text("v2\n")
        second = advisories.source_stamp(repo)
        self.assertIsNotNone(first)
        self.assertIsNotNone(second)
        self.assertNotEqual(first, second)

    def test_a_standing_condition_is_said_once_until_its_interval_passes(self):
        with patch("builtins.print"):
            self.assertTrue(advisories.announce("a", "queue_backlog", "first", now=0))
            self.assertFalse(advisories.announce("a", "queue_backlog", "second", now=60))
            self.assertTrue(advisories.announce("a", "holding_queue", "other", now=60))
            self.assertTrue(advisories.announce("a", "queue_backlog", "later",
                                                now=advisories.NOTICE_REPEAT_SECONDS + 1))

    def test_notices_name_the_subject_and_stay_advisory(self):
        exclusive = run("a", "test:integration", "running", started_at=NOW - 4000, workers=6, **EXCLUSIVE)
        waiting = run("b", "check-fast", "queued", queued_at=NOW - 3600)
        status = self.observe(self.status([exclusive, waiting]))
        lines = list(advisories.notices(status))
        self.assertEqual([subject for subject, _, _ in lines], ["queue", "a"])
        self.assertTrue(all(text.endswith(advisories.TRAILER) for _, _, text in lines))
        self.assertIn("test:integration (a): holding_queue", lines[1][2])

    def test_a_superseded_capture_is_told_only_to_the_request_waiting_on_it(self):
        directory = self.root / "batch"
        directory.mkdir()
        (directory / "source.json").write_text(json.dumps({"source_stamp": "captured"}))
        status = self.status([batch("b-batch", ["member"], directory)])
        with patch.object(advisories, "source_stamp", return_value="live"):
            advisories.observe(self.queue, status, now=NOW)
        codes = lambda ticket: [code for _, code, _ in advisories.notices(status, ticket)]
        self.assertEqual(codes("member"), ["source_superseded"])
        self.assertEqual(codes(None), [], "every checkout supersedes captures; peers are not told")
        self.assertEqual(codes("stranger"), [])

    def test_admission_notice_states_exclusivity_backlog_and_usual_runtime(self):
        for seconds in (2400, 2500, 2600):
            history.record_duration(self.queue, ["test:integration"], seconds)
        waiting = run("b", "check-fast", "queued", queued_at=NOW - 60)
        notice = advisories.admission_notice(self.queue, self.status([waiting]), "test:integration",
                                             {"locks": ["*"], "workers": 6})
        self.assertIn("no other verification runs while it holds its 6-worker admission", notice)
        self.assertIn("recent runs took about 42 min", notice)
        self.assertIn("1 request already queued", notice)

    def test_admission_notice_states_only_host_facts_when_nothing_is_known(self):
        notice = advisories.admission_notice(self.queue, self.status(), "test:integration",
                                             {"locks": ["*"], "workers": 6})
        self.assertEqual(notice, "test execution: test:integration takes exclusive admission: "
                                 "no other verification runs while it holds its 6-worker admission")

    def test_admission_notice_names_what_a_declared_invocation_holds(self):
        notice = advisories.admission_notice(self.queue, self.status(), "build:lycaon-dev",
                                             {"locks": ["dev-engine", "scanners"], "workers": 3})
        self.assertEqual(notice, "test execution: build:lycaon-dev runs outside a shared batch: it holds "
                                 "dev-engine, scanners and 3 workers for its whole run; other work continues")


WHOLE = expand(["comments:check"])[0]
SELECTED = expand(["test:runner"], ["-k", "fixture"])[0]


class StageRuntimeTests(unittest.TestCase):
    def publish(self, root, entry, code=0, stage=WHOLE):
        queue = SimpleNamespace(root=root, history=root, locked=nullcontext)
        log = root / 'stage.log'
        log.write_text('')
        executor = SimpleNamespace(queue=queue, directory=root, running={'request': {0}},
                                   cache={}, finished=set(), stages=[])
        job = {'first': stage, 'key': 'fixture', 'packages': [],
               'result': {'stage_id': 'stage-001', 'names': [stage['name']], 'queued_at': 100,
                          'consumers': ['request'], 'log': str(log)},
               'result_path': root / 'stage.json', 'consumers': ['request'],
               'future': SimpleNamespace(result=lambda: code),
               'reservation': SimpleNamespace(entry=entry),
               'needs': [({'ticket': 'request'}, 0, {}, [])]}
        with patch.object(execution.time, 'time', return_value=204):
            execution.Executor.publish_stage(executor, job)
        return json.loads((root / 'stages.json').read_text())[0], history.read_history(queue)

    def test_queue_wait_never_inflates_the_completed_runtime_sample(self):
        with tempfile.TemporaryDirectory() as temporary:
            result, measured = self.publish(Path(temporary), {'started_at': 200, 'admitted_workers': 5})
        self.assertEqual((result['queued_at'], result['started_at'], result['finished_at']), (100, 200, 204))
        self.assertEqual(history.samples(measured, WHOLE['name']), [4])

    def test_receipt_keeps_the_launch_grant_after_releasing_workers(self):
        entry = {'started_at': 200, 'admitted_workers': 5, 'workers': 5}
        entry['workers'] = 2
        with tempfile.TemporaryDirectory() as temporary:
            result, _ = self.publish(Path(temporary), entry)
        self.assertEqual(result['workers'], 5)
        self.assertEqual(entry['workers'], 2)

    def test_failed_selected_unadmitted_and_canceled_stages_never_create_runtime_samples(self):
        admitted = {'started_at': 200, 'admitted_workers': 5}
        for entry, code, stage in ((admitted, 1, WHOLE), (admitted, 0, SELECTED), ({}, 0, WHOLE),
                                   ({}, 130, WHOLE), ({}, 2, WHOLE), (admitted, 143, WHOLE)):
            with self.subTest(entry=entry, code=code, stage=stage['name']), tempfile.TemporaryDirectory() as temporary:
                result, measured = self.publish(Path(temporary), entry, code, stage)
                self.assertEqual((result['queued_at'], result['finished_at']), (100, 204))
                self.assertEqual('started_at' in result, 'started_at' in entry)
                self.assertEqual(measured, {})


class WaitAdvisoryTests(unittest.TestCase):
    def test_wait_advisory_scanner_handles_split_lines_pressure_and_omits_identifier_shaped_secrets(self):
        from verification_lifecycle import wait_advisory
        # Identifier-shaped single lowercase secret in step and subtest name must never pass through.
        secret_word = "secretwordcanary"
        unsupported_payload = json.dumps({
            "type": "wait_advisory",
            "id": 3,
            "test": f"TestSource/{secret_word}",
            "step": secret_word,
        })
        idle_payload = json.dumps({
            "type": "wait_advisory",
            "id": 4,
            "test": "TestSessionDrain",
            "step": "session_idle_publication",
        })
        recovery_payload = json.dumps({
            "type": "wait_advisory",
            "id": 5,
            "test": "TestSourceReopen",
            "step": "source_watch_recovery_after_resync",
        })
        stream = (
            b"normal output line\n"
            + b"x" * (wait_advisory.MAX_LINE_BYTES + 200) + b"\n"
            + b"\x16wait advisory: " + unsupported_payload.encode() + b"\r\n"
            + b"wait advisory: " + idle_payload.encode() + b"\n"
            + b"wait advisory: " + recovery_payload.encode() + b"\n"
            + b"wait advisory: not-json\n"
        )
        for chunk_size in (1, 7, 64, len(stream)):
            with self.subTest(chunk_size=chunk_size):
                scanner = wait_advisory.StreamScanner()
                found = []
                for idx in range(0, len(stream), chunk_size):
                    found.extend(scanner.feed(stream[idx:idx + chunk_size]))
                found.extend(scanner.finish())
                self.assertEqual(len(found), 3)
                first, second, third = found
                self.assertEqual((first["wait_id"], first["test"], first["step"]),
                                 (3, "TestSource", wait_advisory.UNSPECIFIED_STEP))
                self.assertEqual((second["test"], second["step"]),
                                 ("TestSessionDrain", "session_idle_publication"))
                self.assertEqual((third["test"], third["step"]),
                                 ("TestSourceReopen", "source_watch_recovery_after_resync"))
                record = wait_advisory.build_record(first, stage="stage-001", package="fixture/source", workers=2)
                progress_line = wait_advisory.format_progress_line(record)
                self.assertNotIn(secret_word, json.dumps(record))
                self.assertNotIn(secret_word, progress_line)

        # Output pressure: flood of advisory lines is strictly capped.
        flood = wait_advisory.StreamScanner(max_records=4)
        line = b'wait advisory: {"type":"wait_advisory","id":1,"test":"TestFlood","step":"unspecified_wait"}\n'
        emitted = flood.feed(line * 20)
        self.assertEqual(len(emitted), 4)
        self.assertEqual(flood.finish(), [])

        # Trailing line without newline and invalid field shapes are handled safely.
        tail = wait_advisory.StreamScanner()
        self.assertEqual(tail.feed(b'wait advisory: {"type":"wait_advisory","id":9,"test":"TestTail","step":"session_idle_publication"}'), [])
        self.assertEqual(len(tail.finish()), 1)
        self.assertIsNone(wait_advisory.parse_line('wait advisory: {"type":"other","id":1,"test":"A","step":"s"}'))
        self.assertIsNone(wait_advisory.parse_line('wait advisory: {"type":"wait_advisory","id":-1,"test":"A","step":"s"}'))
        self.assertEqual(wait_advisory.safe_test_id(None), wait_advisory.UNKNOWN_TEST)
        self.assertEqual(wait_advisory.safe_stage_id(None), wait_advisory.UNKNOWN_STAGE)
        self.assertEqual(wait_advisory.safe_package_id(None), wait_advisory.UNKNOWN_PACKAGE)

        # Deeply nested JSON under MAX_LINE_BYTES must drop cleanly without crashing supervision.
        deep_nested = b"wait advisory: " + (b"[" * 2000) + (b"]" * 2000) + b"\n"
        self.assertLess(len(deep_nested), wait_advisory.MAX_LINE_BYTES)
        valid_after = (
            b'wait advisory: {"type":"wait_advisory","id":9,'
            b'"test":"TestAfterMalformed","step":"session_idle_publication"}\n'
        )
        malformed_scanner = wait_advisory.StreamScanner()
        recovered = malformed_scanner.feed(deep_nested + valid_after) + malformed_scanner.finish()
        self.assertEqual(len(recovered), 1)
        self.assertEqual((recovered[0]["wait_id"], recovered[0]["test"], recovered[0]["step"]),
                         (9, "TestAfterMalformed", "session_idle_publication"))

    def test_long_lived_wait_surfaces_in_advisories_without_changing_admission(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            batch_dir = root / "batch-1"
            batch_dir.mkdir()
            record = {
                "type": "wait_advisory", "stage": "stage-001", "package": "fixture/session",
                "workers": 2, "wait_id": 1, "test": "TestRecover", "step": "session_idle_publication",
                "observed_at": NOW,
            }
            (batch_dir / "progress.json").write_text(json.dumps({
                "stages": {"stage-001": {"names": ["test:integration"], "consumers": ["r1"],
                                         "wait_advisories": [record]}},
            }))
            queue = SimpleNamespace(root=root, history=root, locked=contextlib.nullcontext)
            entry = batch("b-1", ["r1"], directory=batch_dir)
            status = {"runs": [entry], "operations": [], "paused": None,
                      "capacity": {"workers": 4, "reserved": 2, "available": 2}}
            with patch.object(advisories, "source_stamp", return_value=None):
                advisories.observe(queue, status, now=NOW)
            found = [item for item in entry.get("advisories", []) if item["code"] == "long_lived_wait"]
            self.assertEqual(len(found), 1)
            self.assertEqual(found[0]["action"], "none")
            self.assertEqual(found[0]["waits"], [record])
            self.assertEqual(entry["state"], "running")


if __name__ == "__main__":
    unittest.main()
