"""Test CF05 scenario verdicts with independent filesystem and feed witnesses."""

import hashlib
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from catalog_feed_search.families import cf05_change_feed as feed
from catalog_feed_search.families.cf05_generators import F04Case, F05Case, F06Case
from catalog_feed_search.seeds import BASE_SEED_PRIMARY, ReplaySelector


def _frame(*paths, resync=False):
    return {"topic": "source_changed", "data": {"project_id": "project", "resync": resync,
                                               "changes": [{"path": path, "root_id": root} for path, root in paths]}}


class TestCF05CaseControls(unittest.TestCase):
    def test_f03_uses_real_outside_bytes_and_retains_editor_reread_evidence(self):
        for defect in (None, "missing draft", "settled during mutation", "missing index observation"):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                work = Path(tmp)
                case = feed.generate_f03_case(BASE_SEED_PRIMARY, 1)
                root = work / case.case_id
                client = Mock(base_url="loopback", token="fixture", driver=Mock())
                client.driver.attach_project.return_value = ("project", ["root"])
                before = {"coverage": [{"root_id": "root", "discovery_complete": False}]}
                after = {"coverage": [{"root_id": "root", "discovery_complete": defect == "settled during mutation"}]}
                if defect == "missing index observation":
                    after = {}
                client.driver.get_source_index.side_effect = [before, after]
                client.observe_editor_document.return_value = {"id": "doc"}
                client.get_source_walk_all.return_value = {"files": [{"path": case.open_tab_path}]}

                def open_document(_project, _rid, path, *, client_id):
                    if client_id.startswith("f03-check-") and defect != "missing draft":
                        return {"id": "doc", "base_sha256": hashlib.sha256((root / path).read_bytes()).hexdigest()}
                    return {"id": "doc"}

                client.open_editor_document.side_effect = open_document
                sub = Mock()
                sub.frames.return_value = [_frame((case.open_tab_path, "root"))]
                catalog = SimpleNamespace(reason="settled reference matched")
                with patch.object(feed, "LiveSSESubscriber", return_value=sub), patch.object(feed.time, "sleep"), \
                        patch.object(feed, "_reconcile_catalog_against_reference", return_value=(True, catalog, {})):
                    result = feed.run_f03_instance(client, case, work, None)
                expected = {None: "PASS", "missing draft": "DEFECT"}.get(defect, "UNKNOWN")
                self.assertEqual(result.verdict, expected)
                self.assertGreater(result.details["op_count"], 0)
                self.assertTrue(result.details["tab_in_history"])
                self.assertEqual(result.details["sse_frames"], 1)
                client.observe_editor_document.assert_called_once_with("project", "doc")
                client.delete_project.assert_called_once_with("project")
                sub.close.assert_called_once()

    def test_f04_routes_require_complete_effects_and_an_exact_draining_change(self):
        routes = {
            "create": ("created.txt", 1, ("create_source_entry",)),
            "write": ("seed.txt", 1, ("write_source_file",)),
            "rename": ("renamed.txt", 1, ("rename_source_entry",)),
            "rename_no_dup": ("renamed.txt", 1, ("rename_source_entry",)),
            "copy": ("copied.txt", 1, ("copy_source_entry",)),
            "delete": ("seed.txt", 1, ("delete_source_entry",)),
            "write_then_outside": ("seed.txt", 2, ("write_source_file",)),
            "copy_then_delete": ("copied.txt", 2, ("copy_source_entry", "delete_source_entry")),
        }
        cases = [(name, None) for name in routes]
        cases.extend([("write_then_outside", "missing effect"), ("copy_then_delete", "duplicate effect"),
                      ("write", "resync only"), ("rename", "other root"), ("create", "not ready"),
                      ("create", "unsettled catalog")])
        for route, defect in cases:
            with self.subTest(route=route, defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                case = F04Case("controlled", ReplaySelector(BASE_SEED_PRIMARY, "F04", 0), route)
                client = Mock(base_url="loopback", token="fixture", driver=Mock())
                client.driver.attach_project.return_value = ("project", ["root"])
                path, expected, calls = routes[route]
                count = expected - 1 if defect == "missing effect" else expected + 1 if defect == "duplicate effect" else expected
                client.get_source_walk_all.return_value = {
                    "files": [{"root_id": "root", "path": path, "effects": [{}] * count},
                              {"root_id": "foreign", "path": path, "effects": [{}]}],
                }
                initial = _frame()
                frames = [initial, _frame(*[(path, "foreign" if defect == "other root" else "root")] * expected)]
                if defect == "resync only":
                    frames.append(_frame(resync=True))
                else:
                    frames.append(_frame((feed.DRAIN_SENTINEL_REL_PATH, "root")))
                subscriber = Mock()
                subscriber.wait_ready.return_value = defect != "not ready"
                collected = 0

                def wait(predicate, *, max_wait_s):
                    nonlocal collected
                    collected += 1
                    visible = frames[:1] if collected == 1 else frames
                    return visible, predicate(visible)

                subscriber.wait_for_frames.side_effect = wait
                with patch.object(feed, "LiveSSESubscriber", return_value=subscriber), \
                        patch.object(feed, "wait_catalog_settled", return_value=(defect != "unsettled catalog", 1, {})), \
                        patch.object(feed.time, "sleep"):
                    result = feed.run_f04_instance(client, case, root, None)
                expected_verdict = (
                    "PASS" if defect is None else
                    "UNKNOWN" if defect in ("not ready", "unsettled catalog", "resync only") else "DEFECT"
                )
                self.assertEqual(result.verdict, expected_verdict)
                client.delete_project.assert_called_once_with("project")
                if defect == "unsettled catalog":
                    subscriber.start.assert_not_called()
                else:
                    subscriber.close.assert_called_once()
                if defect not in ("unsettled catalog", "not ready"):
                    self.assertEqual(result.details["drained"], defect != "resync only")
                    self.assertEqual(result.details["walk_effect_counts"][path], count)
                    for operation in calls:
                        getattr(client, operation).assert_called_once()
                    if route == "write_then_outside":
                        self.assertEqual((root / case.case_id / "seed.txt").read_bytes(), b"outside overwrite controlled\n")

    def test_f05_executes_disposable_git_movements_and_rejects_unscoped_git_evidence(self):
        moves = ("checkout", "commit", "empty_commit", "rebase", "stash_cycle", "pull", "reset_hard")
        for defect in (None, "unknown operation", "resync only"):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                client = Mock(base_url="loopback", token="fixture", driver=Mock())
                client.driver.attach_project.return_value = ("project", ["root"])
                client.get_source_walk_all.return_value = {
                    "git_changes": [] if defect == "resync only" else [{"id": "effect-version"}],
                    "files": [] if defect == "resync only" else [{"path": "app.txt", "effects": [
                        {"git_change_id": "wrong" if defect == "unknown operation" else "effect-version"},
                    ]}],
                }
                subscriber = Mock()
                subscriber.wait_ready.return_value = True
                initial = _frame()
                separate = {"topic": "source_changed", "data": {"project_id": "project",
                            "resync": defect == "resync only", "git_changed": defect != "resync only"}}

                def wait(predicate, *, max_wait_s):
                    frames = [initial] if max_wait_s == 4.0 else [initial, separate]
                    return frames, predicate(frames)

                subscriber.wait_for_frames.side_effect = wait
                case = F05Case("git", ReplaySelector(BASE_SEED_PRIMARY, "F05", 0), moves)
                with patch.dict(os.environ, {"GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1"}), \
                        patch.object(feed, "wait_catalog_settled", return_value=(True, 1, {})), \
                        patch.object(feed, "LiveSSESubscriber", return_value=subscriber), patch.object(feed.time, "sleep"), \
                        patch.object(feed, "_reconcile_catalog_against_reference", return_value=(True, SimpleNamespace(reason=""), {})):
                    result = feed.run_f05_instance(client, case, root, None)
                self.assertEqual(result.verdict, "PASS" if defect is None else "DEFECT")
                self.assertEqual(result.details["executed_moves"], len(moves))
                self.assertFalse((root / "git" / "repo" / "reset_tmp.txt").exists())
                self.assertTrue((root / "git" / "repo" / "remote_file.txt").exists())
                client.delete_project.assert_called_once_with("project")
                subscriber.close.assert_called_once()

    def test_f06_restarts_close_all_owned_streams_and_require_exact_final_wakes(self):
        for defect in (None, "resync only", "wrong stale error", "initial connection failed"):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                case = F06Case("reconnect", ReplaySelector(BASE_SEED_PRIMARY, "F06", 1), 2, 2, 2,
                               test_stale_cursor=True, test_hidden_surface=True)
                client = Mock(base_url="loopback", token="fixture", driver=Mock())
                client.driver.attach_project.return_value = ("project", ["root"])
                client.probe_sse_cursor.return_value = (409, {
                    "code": "unrelated" if defect == "wrong stale error" else "event_replay_unavailable",
                    "details": {"event_cursor": "fresh"},
                })
                subs = []

                def stream(_url, _token, *, project_id, client_id, after=""):
                    self.assertEqual(project_id, "project")
                    sub = Mock(http_status=409)
                    sub.last_cursor.return_value = "prior"
                    sub.frames.return_value = []
                    sub.wait_ready.return_value = not (
                        (not subs and defect == "initial connection failed") or client_id.endswith("-c0-r0")
                    )

                    def wait(predicate, **_kwargs):
                        frames = [_frame(("burst.txt", "root"))] if client_id.endswith("-c0") else []
                        frames.append(_frame(resync=True) if defect == "resync only" else _frame(("final_wake.txt", "root")))
                        return frames, predicate(frames)

                    sub.wait_for_frames.side_effect = wait
                    subs.append((client_id, after, sub))
                    return sub

                with patch.object(feed, "wait_catalog_settled", return_value=(True, 1, {})), \
                        patch.object(feed, "CursorSSESubscriber", side_effect=stream):
                    result = feed.run_f06_instance(client, case, root, None)
                expected = {None: "PASS", "initial connection failed": "UNKNOWN"}.get(defect, "DEFECT")
                self.assertEqual(result.verdict, expected)
                client.delete_project.assert_called_once_with("project")
                for _, _, sub in subs:
                    sub.close.assert_called_once()
                if defect != "initial connection failed":
                    self.assertEqual(result.details["drop_count"], 2)
                    expected_cursor = "" if defect == "wrong stale error" else "fresh"
                    self.assertIn(("f06-reconnect-reopened", expected_cursor), [(client_id, after) for client_id, after, _ in subs])
                    self.assertTrue((root / case.case_id / "final_wake.txt").is_file())
