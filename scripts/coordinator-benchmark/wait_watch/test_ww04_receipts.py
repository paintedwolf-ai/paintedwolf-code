"""Verify WW04 verdicts against controlled sidecar replies and durable evidence."""

from contextlib import ExitStack, closing, contextmanager
import json
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch

from capture_storage import ledger_path
from wait_watch import suite_ww04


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
