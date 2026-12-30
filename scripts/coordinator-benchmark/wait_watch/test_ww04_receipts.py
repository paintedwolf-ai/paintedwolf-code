"""Verify WW04 verdicts against controlled sidecar replies and durable evidence."""

from contextlib import ExitStack, closing, contextmanager
import json
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, call, patch

from capture_storage import ledger_path
from wait_watch import suite_ww04
from wait_watch.barriers import BarrierTimeoutError


def watch_reply(handle, watch_id):
    return ("register", {"outcome": "returned"}, {
        "handle": handle,
        "watch_id": watch_id,
        "wait_condition": {"kind": "watch_match", "handles": [handle]},
    })


@contextmanager
def sidecar_fixture():
    with tempfile.TemporaryDirectory() as temporary, ExitStack() as patches:
        root = Path(temporary)
        application = Mock(process=None, url="http://127.0.0.1:1", token="fixture")
        application.request.return_value = {}
        application.submission_settled.return_value = True
        application.wait_for.side_effect = lambda predicate, *_args, **_kwargs: predicate()
        driver = Mock()
        patches.enter_context(patch.object(
            suite_ww04, "_make_wait_watch_app_factory", return_value=lambda _: application,
        ))
        collector = patches.enter_context(patch.object(suite_ww04, "SSECollector"))
        patches.enter_context(patch.object(
            suite_ww04, "create_isolated_session", return_value=("session", "project", "", ""),
        ))
        patches.enter_context(patch.object(suite_ww04, "WaitWatchDriver", return_value=driver))
        parked = patches.enter_context(patch.object(suite_ww04, "_confirm_parked_lease"))
        yield root, application, driver, collector, parked


def storage(root, case, statements):
    path = ledger_path(root / case / "app")
    path.parent.mkdir(parents=True, exist_ok=True)
    with closing(sqlite3.connect(path)) as db:
        db.executescript(statements)
        db.commit()


class WW04ReceiptTests(unittest.TestCase):
    def test_c07_forwards_the_condition_and_checks_the_resumed_message(self):
        case = suite_ww04.WW04_SLOTS[0]
        for resumed in ("Wait ended: watch_match (satisfied)\n\nwatch-17 exited", "A different completion"):
            with self.subTest(resumed=resumed), sidecar_fixture() as fixture:
                root, app, driver, collector, parked = fixture
                reply = watch_reply("watch-17", "id-17")
                driver.call_command.return_value = ("command", {"outcome": "running"}, "program-9")
                driver.call_watch.side_effect = (
                    reply,
                    ("invalid", {"outcome": "rejected", "codes": ["WATCH_CONDITION_INVALID"]}, {}),
                )
                driver.call_wait.return_value = ("wait", {"outcome": "completed"}, {"status": "parked"})
                driver.await_pending.return_value = {"messages": [{"content": resumed}]}
                with patch.object(suite_ww04, "ProcessBarrier") as barrier:
                    bundle = suite_ww04.run_slot_c07(root, engine_bin=None, seed=5, timeout_s=1)

                driver.call_wait.assert_called_once_with(
                    [reply[2]["wait_condition"]], until_complete=True, timeout_ms=1000,
                    reason="WW04 C07 verbatim watch_match",
                )
                parked.assert_called_once()
                barrier.return_value.release.assert_called_once()
                self.assertTrue(bundle["checks"]["actionable_recovery_on_invalid_arg"])
                self.assertEqual(bundle["verdict"], "pass" if "watch-17" in resumed else "fail")
                self.assertEqual(json.loads((root / case / "evidence-bundle.json").read_text()), bundle)
                app.close.assert_called_once_with(cleanup=False)
                collector.return_value.close.assert_called_once()

    def test_c07_barrier_timeout_records_incomplete_and_closes_the_sidecar(self):
        with sidecar_fixture() as fixture:
            root, app, driver, collector, _ = fixture
            driver.call_command.return_value = ("command", {"outcome": "running"}, "program-9")
            with patch.object(suite_ww04, "ProcessBarrier") as barrier:
                barrier.return_value.wait_reached.side_effect = BarrierTimeoutError(
                    "fixture did not start", phase="barrier reached", diagnostics={"command": "program-9"},
                )
                bundle = suite_ww04.run_slot_c07(root, engine_bin=None, seed=5, timeout_s=1)

            self.assertEqual(bundle["verdict"], "incomplete")
            self.assertEqual(bundle["barrier_error"]["diagnostics"], {"command": "program-9"})
            driver.call_watch.assert_not_called()
            app.close.assert_called_once_with(cleanup=False)
            collector.return_value.close.assert_called_once()

    def test_c08_checks_the_other_match_while_parked_and_requires_one_selected_delivery(self):
        case = suite_ww04.WW04_SLOTS[1]
        for extra in ("", "unselected", "prefix-other", "other-active-handle", "duplicate"):
            with self.subTest(extra=extra), sidecar_fixture() as fixture:
                root, _, driver, _, parked = fixture
                selected = watch_reply("watch-selected", "selected")
                unselected = watch_reply("watch-17", "other")
                driver.call_command.side_effect = (
                    ("sel", {"outcome": "running"}, "program-selected"),
                    ("other", {"outcome": "running"}, "program-other"),
                )
                driver.call_watch.side_effect = (selected, unselected)
                driver.call_wait.return_value = ("wait", {}, {"status": "parked"})
                driver.await_pending.return_value = {"messages": [{"content": "completion for watch-selected"}]}
                selected_barrier, other_barrier = Mock(), Mock()

                def release_other():
                    statements = """
                        CREATE TABLE wait_leases (id TEXT, session_id TEXT, status TEXT);
                        INSERT INTO wait_leases VALUES ('lease', 'session', 'armed');
                        CREATE TABLE watch_registrations (watch_id TEXT, session_id TEXT);
                        INSERT INTO watch_registrations VALUES ('selected', 'session'), ('other', 'session');
                        CREATE TABLE watch_matches (watch_id TEXT, reservation_state TEXT, evidence_json TEXT);
                        INSERT INTO watch_matches VALUES ('other', 'pending', '{}');
                        CREATE TABLE watch_deliveries (session_id TEXT, destination_kind TEXT,
                                                       payload_json TEXT, watch_ids_json TEXT);
                    """
                    if extra == "unselected":
                        statements += """
                            INSERT INTO watch_deliveries VALUES ('session', 'lease', '{"watch_handle":"watch-17"}', '["other"]');
                        """
                    elif extra == "prefix-other":
                        statements += """
                            INSERT INTO watch_deliveries VALUES ('session', 'lease', '{"watch_handle":"watch-170"}', '["other-170"]');
                        """
                    storage(root, case, statements)
                    selected_barrier.release.assert_not_called()

                def release_selected():
                    other_barrier.wait_child_exited.assert_called_once()
                    statement = """
                        INSERT INTO watch_deliveries VALUES ('session', 'lease', '{"watch_handle":"watch-selected"}', '["selected"]');
                    """
                    if extra == "other-active-handle":
                        statement += """
                            INSERT INTO watch_deliveries VALUES ('session', 'lease', '{"active_handles":["watch-selected","watch-17"]}', '["other"]');
                        """
                    if extra == "duplicate":
                        statement += statement
                    storage(root, case, statement)

                other_barrier.release.side_effect = release_other
                selected_barrier.release.side_effect = release_selected
                with patch.object(suite_ww04, "ProcessBarrier", side_effect=(selected_barrier, other_barrier)):
                    bundle = suite_ww04.run_slot_c08(root, engine_bin=None, seed=5, timeout_s=1)

                driver.call_wait.assert_called_once_with(
                    [selected[2]["wait_condition"]], until_complete=True, timeout_ms=1000,
                    reason="WW04 C08 wait only on selected watch",
                )
                parked.assert_called_once()
                self.assertEqual(bundle["checks"], {
                    "selected_settles": True,
                    "unselected_stays_pending": extra != "unselected",
                    "single_durable_admission": extra != "duplicate",
                })
                self.assertEqual(bundle["verdict"], "fail" if extra in ("unselected", "duplicate") else "pass")

    def test_c10_requires_capacity_specific_rejection_and_durable_release_on_restart(self):
        case = suite_ww04.WW04_SLOTS[2]
        for defect in ("", "missing", "unreleased", "unrelated", "duplicate", "reused"):
            with self.subTest(defect=defect), sidecar_fixture() as fixture:
                root, app, driver, collector, _ = fixture
                distinct = [f"watch-fill-{n}" for n in range(7)]
                if defect == "duplicate":
                    distinct[-1] = distinct[0]
                over = "WATCH_CAPACITY_REACHED" if defect != "unrelated" else "WATCH_CONDITION_INVALID"
                driver.call_watch.side_effect = (
                    watch_reply("watch-old", "old"),
                    *(watch_reply(handle, handle) for handle in distinct),
                    ("over", {"outcome": "rejected", "codes": [over]}, {}),
                    watch_reply("watch-old" if defect == "reused" else "watch-new", "new"),
                )
                driver.call_watch_control.side_effect = (
                    ("inspect", {}, {"handle": "watch-old", "state": "live"}),
                    ("cancel", {}, {"handle": "watch-old", "outcome": "canceled"}),
                )
                driver.await_pending.return_value = {"messages": []}

                def restart(_binary):
                    collector.return_value.close.assert_called_once()
                    statements = """
                        CREATE TABLE watch_registrations
                            (watch_id TEXT, session_id TEXT, handle TEXT, slot_released INTEGER);
                        INSERT INTO watch_registrations VALUES ('other', 'different-session', 'watch-old', 1);
                    """
                    if defect != "missing":
                        released = int(defect != "unreleased")
                        statements += f"""
                            INSERT INTO watch_registrations VALUES ('old', 'session', 'watch-old', {released});
                        """
                    storage(root, case, statements)

                app.cold_restart.side_effect = restart
                bundle = suite_ww04.run_slot_c10_restart(root, engine_bin=None, seed=5, timeout_s=1)

                app.cold_restart.assert_called_once_with(None)
                timers = [entry.args[0]["conditions"][0]["delay_ms"] for entry in driver.call_watch.call_args_list]
                self.assertEqual(len(set(timers)), 10)
                self.assertEqual(driver.call_watch_control.call_args_list, [
                    call({"handle": "watch-old", "operation": "inspect"}),
                    call({"handle": "watch-old", "operation": "cancel"}),
                ])
                self.assertTrue(bundle["checks"]["expiring_watch_survives_restart"])
                self.assertEqual(bundle["checks"]["cancel_after_restart_frees_slot"], not defect)
                self.assertEqual(bundle["verdict"], "fail" if defect else "pass")


class ColdRestartTests(unittest.TestCase):
    def test_restart_preserves_parked_ledger_and_configuration_after_exit(self):
        for manual in (False, True):
            with self.subTest(manual=manual), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                db_path = ledger_path(root)
                db_path.parent.mkdir(exist_ok=True)
                app = Mock(directory=root, config=db_path.parent, manual=manual, token="fixture")
                app.process.poll.side_effect = [None, 0]
                previous = app.process
                next_process = Mock(pid=123)
                with closing(sqlite3.connect(db_path)) as writer:
                    writer.execute("PRAGMA journal_mode=WAL")
                    writer.execute("CREATE TABLE leases (session, state)")
                    writer.execute("INSERT INTO leases VALUES ('selected', 'parked')")
                    writer.commit()
                    wal = Path(str(db_path) + "-wal")
                    self.assertGreater(wal.stat().st_size, 0)

                    def start(argv, *, env, **kwargs):
                        previous.wait.assert_called_once()
                        self.assertEqual(wal.stat().st_size, 0)
                        self.assertEqual(Path(env["LYCAON_CONFIG_DIR"]), db_path.parent)
                        self.assertEqual(env["LYCAON_LLM_MANUAL"], str(int(manual)))
                        self.assertEqual(env["LYCAON_ADDR"], f"127.0.0.1:{app.port}")
                        selected = Path(argv[argv.index("--db") + 1])
                        with closing(sqlite3.connect(selected.as_uri() + "?mode=ro", uri=True)) as reader:
                            self.assertEqual(reader.execute("SELECT * FROM leases").fetchall(), [("selected", "parked")])
                        return next_process

                    with patch.object(suite_ww04, "resolve_engine_binary", return_value=("sidecar", {})), \
                            patch.object(suite_ww04.subprocess, "Popen", side_effect=start):
                        try:
                            suite_ww04.RestartableWaitWatchApplication.cold_restart(app, None)
                            self.assertIs(app.process, next_process)
                            self.assertEqual(json.loads((root / "ownership.json").read_text()),
                                             {"pid": next_process.pid, "port": app.port})
                            app.ready.assert_called_once()
                        finally:
                            app.log.close()
