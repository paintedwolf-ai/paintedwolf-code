"""Exercise WW05 dispatch and stored witnesses using isolated project fixtures."""

from contextlib import ExitStack, closing, contextmanager, redirect_stdout
import io
import json
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, patch

from capture_storage import ledger_path
from wait_watch import suite_ww05


class SidecarFixture:
    def __init__(self, root):
        self.root = root
        self.app_dir = root / "app"
        self.app_dir.mkdir()
        self.project_dir = root / "project"
        self.application = Mock(
            process=None, directory=self.app_dir, url="http://127.0.0.1:1",
            config=self.app_dir / "config", token="ww05-fixture", manual=True,
        )
        self.application.request.return_value = {"projects": [{
            "id": "project", "roots": [{"id": "root-id", "label": "@observed"}],
        }]}
        self.application.submission_settled.return_value = True
        self.driver = Mock()
        self.driver._dump_state.return_value = {"status": "fixture"}
        self.driver.call_watch.return_value = ("register", {"outcome": "completed"}, {
            "handle": "watch-live",
            "watch_id": "observed-watch",
            "wait_condition": {"kind": "watch_match", "handles": ["watch-live"]},
        })
        self.driver.call_wait.return_value = ("wait", {"outcome": "completed"}, {"status": "parked"})
        self.driver.await_pending.return_value = {
            "session_id": "session",
            "messages": [{"role": "user", "content": "Match delivered for watch-live"}],
        }

    def write_evidence(self, entries, *, completed=False):
        ledger_path(self.app_dir).parent.mkdir(exist_ok=True)
        with closing(sqlite3.connect(ledger_path(self.app_dir))) as db:
            db.executescript("""
                CREATE TABLE watch_registrations (
                    watch_id TEXT, session_id TEXT, state TEXT, terminal_outcome TEXT
                );
                CREATE TABLE watch_matches (watch_id TEXT, evidence_json TEXT);
                INSERT INTO watch_registrations VALUES ('unrelated-watch', 'unrelated-session', 'live', '');
            """)
            db.execute(
                "INSERT INTO watch_registrations VALUES ('observed-watch', 'session', ?, ?)",
                ("terminal", "completed") if completed else ("live", ""),
            )
            db.executemany(
                "INSERT INTO watch_matches VALUES (?, ?)",
                [(watch_id, json.dumps(evidence)) for watch_id, evidence in entries],
            )
            db.commit()

    def run(self, runner):
        return runner(self.root, engine_bin=None, timeout_s=1,
                      app_factory=lambda _: self.application)


@contextmanager
def sidecar_fixture():
    with tempfile.TemporaryDirectory() as temporary, ExitStack() as patches:
        fixture = SidecarFixture(Path(temporary))
        fixture.collector = patches.enter_context(patch.object(suite_ww05, "SSECollector"))
        patches.enter_context(patch.object(
            suite_ww05, "create_isolated_session", return_value=("session", "project", "root-id", ""),
        ))
        patches.enter_context(patch.object(suite_ww05, "WaitWatchDriver", return_value=fixture.driver))
        fixture.parked = patches.enter_context(patch.object(suite_ww05, "_confirm_parked_lease"))
        yield fixture


class WW05ReceiptTests(unittest.TestCase):
    def test_c14_grades_durable_cursor_range_for_the_live_program(self):
        for handle in ("program", "other-program"):
            with self.subTest(handle=handle), sidecar_fixture() as fixture:
                barrier = fixture.project_dir / ".ww05-c14"

                def launch(*_args, **_kwargs):
                    self.assertTrue((barrier / "burst_writer.py").is_file())
                    (barrier / "reached").write_text("ready")
                    return "command", {"outcome": "running"}, "program"

                def resumed(_phase):
                    self.assertTrue((barrier / "release").is_file())
                    fixture.parked.assert_called_once()
                    fixture.write_evidence([("observed-watch", {
                        "kind": "process_output", "handle": handle, "end_cursor": 400,
                    })])
                    return {"session_id": "session", "messages": [{"content": "Burst delivered"}]}

                fixture.driver.call_command.side_effect = launch
                fixture.driver.call_watch.side_effect = (
                    ("catchup", {"outcome": "completed"}, {
                        "handle": "watch-catchup", "watch_id": "catchup", "pending_matches": 1,
                    }),
                    fixture.driver.call_watch.return_value,
                )
                fixture.driver.await_pending.side_effect = resumed
                result = fixture.run(suite_ww05.run_c14_cursor_burst_wrap)
                self.assertEqual(fixture.driver.call_watch.call_args_list[0].args[0], {
                    "conditions": [{"kind": "process_output", "handle": "program", "cursor": 0}],
                })
                self.assertTrue((barrier / "exit_gate").is_file())
                self.assertTrue(result["slot_assertions"]["catchup_matched_pre_reg"])
                self.assertEqual(result["slot_assertions"]["cursor_advanced_past_pre_reg"], handle == "program")

    def test_c15_requires_attribution_on_the_exact_external_write(self):
        for actor in ("unattributed", "you", None):
            with self.subTest(actor=actor), sidecar_fixture() as fixture:
                watched = fixture.project_dir / "watched.txt"

                def parked(*_args):
                    self.assertEqual(watched.read_text(), "initial-v1\n")

                def resumed(_phase):
                    self.assertEqual(watched.read_text(), "external-writer-v2\n")
                    fixture.write_evidence([
                        ("unrelated-watch", {"kind": "file_change", "path": "watched.txt", "actor_class": "unattributed"}),
                        ("observed-watch", {"kind": "file_change", "path": "wrong.txt", "actor_class": "unattributed"}),
                        ("observed-watch", {"kind": "file_change", "path": "watched.txt", "actor_class": actor}),
                    ])
                    return {"session_id": "session", "messages": [{"content": "File change delivered"}]}

                fixture.parked.side_effect = parked
                fixture.driver.await_pending.side_effect = resumed
                result = fixture.run(suite_ww05.run_c15_file_attribution)
                self.assertEqual(fixture.driver.call_watch.call_args.args[0]["conditions"], [
                    {"kind": "file_change", "root": "observed", "path": "watched.txt"},
                ])
                self.assertTrue(result["slot_assertions"]["matched_exact_path"])
                self.assertEqual(result["slot_assertions"]["external_file_is_unattributed"], actor == "unattributed")
                self.assertEqual(json.loads((fixture.root / "evidence-bundle.json").read_text()), result)

    def test_c15_missing_watch_identity_cannot_credit_another_registration(self):
        with sidecar_fixture() as fixture:
            fixture.driver.call_watch.return_value = "register", {"outcome": "completed"}, {"watch_id": "identified"}
            fixture.write_evidence([("observed-watch", {
                "kind": "file_change", "path": "watched.txt", "actor_class": "unattributed",
            })])
            result = fixture.run(suite_ww05.run_c15_file_attribution)
            self.assertEqual(result["checker_verdict"]["verdict"], "incomplete")
            self.assertEqual(result["barrier_error"]["phase"], "c15.file_watch")
            self.assertFalse(result["slot_assertions"]["file_change_matched"])
            fixture.driver.call_wait.assert_not_called()
            fixture.collector.return_value.close.assert_called_once()

    def test_c16_compares_the_reported_transition_with_independent_git(self):
        for ref in ("refs/heads/main", "refs/heads/unrelated"):
            with self.subTest(ref=ref), sidecar_fixture() as fixture:
                def resumed(_phase):
                    before, after = subprocess.check_output(
                        ["git", "rev-parse", "HEAD^", "HEAD"], cwd=fixture.project_dir, text=True,
                    ).splitlines()
                    fixture.write_evidence([("observed-watch", {
                        "kind": "git_ref", "ref": ref, "before_oid": before, "after_oid": after,
                    })])
                    return {"session_id": "session", "messages": [{"content": "Git ref delivered"}]}

                fixture.driver.await_pending.side_effect = resumed
                result = fixture.run(suite_ww05.run_c16_git_ref)
                self.assertTrue(result["slot_assertions"]["git_ref_matched"])
                self.assertEqual(result["slot_assertions"]["old_new_oids_match_git"], ref == "refs/heads/main")

    def test_c17_preserves_the_store_and_checks_one_elapsed_tick(self):
        for ticks in (1, 2):
            with self.subTest(ticks=ticks), sidecar_fixture() as fixture:
                fixture.application.process = Mock(pid=10)
                fixture.write_evidence([("observed-watch", {"kind": "timer", "tick_count": ticks})], completed=True)
                launch = Mock(return_value=Mock(pid=20))
                launcher = Mock(Popen=launch, STDOUT=subprocess.STDOUT)
                with patch.object(suite_ww05, "resolve_engine_binary", return_value=(Path("/fixture/engine"), None)), \
                        patch.object(suite_ww05, "checkpoint_closed_store") as checkpoint, \
                        patch.object(suite_ww05, "subprocess", launcher):
                    result = fixture.run(suite_ww05.run_c17_timer_sidecar_restart)
                    fixture.application.log.close()
                self.assertEqual(launch.call_args.args[0], [
                    "/fixture/engine", "serve", "--db", str(ledger_path(fixture.app_dir)),
                ])
                self.assertEqual(launch.call_args.kwargs["env"]["LYCAON_API_TOKEN"], "ww05-fixture")
                self.assertEqual(checkpoint.call_count, 2)
                fixture.driver.await_pending.assert_any_call("c17:post_restart_timer_wake")
                self.assertTrue(result["slot_assertions"]["real_sidecar_restart"])
                self.assertTrue(result["slot_assertions"]["timer_completed_terminal"])
                self.assertEqual(result["slot_assertions"]["timer_fired_exactly_once"], ticks == 1)

    def test_cli_reports_a_retained_defect_through_nonzero_exit(self):
        slot = suite_ww05.WW05_SLOTS[0]
        with tempfile.TemporaryDirectory() as temporary, redirect_stdout(io.StringIO()):
            out = Path(temporary).resolve(strict=True)
            failure = {"checker_verdict": {"verdict": "fail", "defects": [{"code": "wrong-watch"}]}}
            with patch.dict(suite_ww05.SLOT_RUNNERS, {slot: Mock(return_value=failure)}):
                self.assertEqual(suite_ww05.main(["--engine", "/fixture/engine", "--out", str(out), "--slot", slot]), 1)
            entry = json.loads((out / "ww05-summary.json").read_text())["slots"][0]
            self.assertEqual(entry["defects"], [{"code": "wrong-watch"}])
            self.assertEqual(entry["evidence_path"], str(out / slot / "evidence-bundle.json"))
