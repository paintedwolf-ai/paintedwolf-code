"""Test CF05 scenario verdicts with independent filesystem and feed witnesses."""

import hashlib
import io
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch
from urllib.error import HTTPError

from catalog_feed_search.checker import ProductCatalogAnswer, walk_entries_to_catalog_items
from catalog_feed_search.families import cf05_change_feed as feed
from catalog_feed_search.families.cf05_generators import F01Case, F02Case, F04Case, F05Case, F06Case
from catalog_feed_search.references import reference_walk
from catalog_feed_search.seeds import BASE_SEED_PRIMARY, ReplaySelector


def _frame(*paths, resync=False):
    return {"topic": "source_changed", "data": {"project_id": "project", "resync": resync,
                                               "changes": [{"path": path, "root_id": root} for path, root in paths]}}


class TestCF05CaseControls(unittest.TestCase):
    def test_f01_requires_a_matching_path_feed_or_settled_resync(self):
        for fault, expected in ((None, "PASS"), ("drop", "DEFECT"), ("resync", "PASS_DECLARED_GAP"),
                                ("stalled resync", "UNKNOWN"), ("no drain", "UNKNOWN"), ("not ready", "UNKNOWN")):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                work = Path(tmp)
                root = work / "mixed"
                selector = ReplaySelector(BASE_SEED_PRIMARY, "F01", 0)
                case = F01Case("mixed", selector, feed.TreeSpec(selector, (feed.TreeEntrySpec("old.txt", "file", b"before"),)),
                               feed.ChangeScript(selector, (feed.ChangeOp("atomic_replace", "old.txt", content=b"after"),
                                                                  feed.ChangeOp("create", "new/leaf.txt", content=b"leaf"))))
                client = Mock(base_url="loopback", token="fixture", driver=Mock())
                client.driver.attach_project.return_value = ("project", ["root"])
                client.driver.walk_catalog_index.side_effect = lambda *_: ProductCatalogAnswer(
                    walk_entries_to_catalog_items(tuple(e for e in reference_walk(root, include_hidden=True) if e.kind == "file"),
                                                  root_id="root"))
                client.get_source_walk_all.return_value = {"files": [{"path": "new/leaf.txt"}]}
                sub = Mock()
                sub.wait_ready.return_value = fault != "not ready"
                initial = _frame()
                changes = [initial]
                if fault in ("resync", "stalled resync"):
                    changes.append(_frame(resync=True))
                elif fault != "no drain":
                    changes.append(_frame((feed.DRAIN_SENTINEL_REL_PATH, "root")))
                    if fault != "drop":
                        event = _frame(("old.txt", "root"), ("new/leaf.txt", "root"), ("new", "root"),
                                       (".tmp.old.txt.1", "root"))
                        for entry in event["data"]["changes"]:
                            entry.update(op="write", origin="external")
                        event["data"]["changes"][-1]["op"] = "delete"
                        changes.append(event)

                def wait(predicate, *, max_wait_s):
                    visible = [initial] if max_wait_s == 3.0 else changes
                    return visible, predicate(visible)

                sub.wait_for_frames.side_effect = wait
                with patch.object(feed, "LiveSSESubscriber", return_value=sub), \
                        patch.object(feed, "wait_catalog_settled", side_effect=[(True, 1, {}), (fault != "stalled resync", 2, {})]):
                    result = feed.run_f01_instance(client, case, work, None)
                self.assertEqual(result.verdict, expected, result.to_dict())
                client.delete_project.assert_called_once_with("project")
                sub.close.assert_called_once()
                if fault == "stalled resync":
                    client.driver.walk_catalog_index.assert_not_called()
                if fault != "not ready":
                    self.assertEqual((root / "old.txt").read_bytes(), b"after")
                    self.assertEqual((root / "new/leaf.txt").read_bytes(), b"leaf")
                    self.assertFalse((root / ".tmp.old.txt.1").exists())

    def test_f02_storms_grade_scoped_paths_and_independent_settled_catalog(self):
        initial = {f"dir_{i:02d}/item_{i:05d}.txt" for i in range(6)}
        expected = {
            "mass_create": {f"storm_{i:02d}/c_{i:05d}.txt" for i in range(3)},
            "mass_rename": {f"moved_storm/m_{i:02d}/item_{i:05d}.txt" for i in range(3)} | set(sorted(initial)[:3]),
            "mass_delete": set(sorted(initial)[:3]),
            "overflow_fanout": {f"fan_0000/f_{i:05d}.txt" for i in range(3)},
            "branch_rewrite": {f"pkg_{i:02d}/f_{i:05d}.txt" for i in range(6)}
                              | {f"storm_new_{i:02d}/new_{i:05d}.txt" for i in range(2)},
        }
        cases = [(kind, None, "PASS") for kind in expected]
        cases += [("mass_create", "foreign root", "DEFECT"), ("mass_create", "stale catalog", "DEFECT"),
                  ("mass_create", "no frames", "DEFECT"), ("mass_create", "resync", "PASS_DECLARED_GAP"),
                  ("mass_create", "stalled", "UNKNOWN")]
        for kind, fault, verdict in cases:
            with self.subTest(kind=kind, fault=fault), tempfile.TemporaryDirectory() as tmp:
                work = Path(tmp)
                root = work / "storm"
                case = F02Case("storm", ReplaySelector(BASE_SEED_PRIMARY, "F02", 0), kind, 6, 3)
                client = Mock(base_url="loopback", token="fixture", driver=Mock())
                client.driver.attach_project.return_value = ("project", ["root"])

                def walk(*_):
                    items = walk_entries_to_catalog_items(tuple(e for e in reference_walk(root, include_hidden=True)
                                                                if e.kind == "file"), root_id="root")
                    return ProductCatalogAnswer(items[:1] if fault == "stale catalog" else items, generation_revision=14)

                client.driver.walk_catalog_index.side_effect = walk
                baseline = _frame()
                if fault == "no frames":
                    complete = [baseline]
                elif fault in ("resync", "stalled"):
                    complete = [baseline, _frame(resync=True)]
                else:
                    paths = [(p, "foreign" if fault == "foreign root" else "root") for p in sorted(expected[kind])]
                    complete = [baseline, _frame(*paths, (feed.DRAIN_SENTINEL_REL_PATH, "root"))]
                sub = Mock()
                sub.wait_ready.return_value = True
                sub.frames.return_value = complete

                def wait(predicate, *, max_wait_s):
                    frames = [baseline] if max_wait_s == 3.0 else complete
                    return frames, predicate(frames)

                sub.wait_for_frames.side_effect = wait
                with patch.dict(os.environ, {"GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1"}), \
                        patch.object(feed, "LiveSSESubscriber", return_value=sub), patch.object(feed.time, "sleep"), \
                        patch.object(feed, "wait_catalog_settled", side_effect=[(True, 1, {"revision": 12}),
                                                                                (fault != "stalled", 2, {"revision": 14})]):
                    result = feed.run_f02_instance(client, case, work, None)
                self.assertEqual(result.verdict, verdict, result.to_dict())
                self.assertEqual(result.details["expected_paths_count"], len(expected[kind]))
                self.assertEqual(result.details["pre_storm_revision"], 12)
                if fault is None:
                    self.assertEqual(result.details["post_storm_revision"], 14)
                client.delete_project.assert_called_once_with("project")
                sub.close.assert_called_once()

    def test_catalog_retries_only_typed_expirations_and_tracks_each_revision(self):
        for revisions, failures, recovery in (((10, 11), 1, "changing_generation_retry_succeeded"),
                                               ((10, 10), 1, "stable_generation_retry_succeeded"),
                                               ((10, 10), 2, "stable_generation_expiration_defect"),
                                               ((10, 11), 2, "failed_to_converge_after_409_retries")):
            with self.subTest(recovery=recovery), tempfile.TemporaryDirectory() as tmp:
                client = Mock()
                bodies = [io.BytesIO(b'{"code":"cursor_generation_expired"}') for _ in range(failures)]
                client.driver.walk_catalog_index.side_effect = [HTTPError("loopback", 409, "expired", {}, stream) for stream in bodies] + [
                    ProductCatalogAnswer((), generation_revision=revisions[-1]),
                ]
                with patch.object(feed, "wait_catalog_settled", side_effect=[(True, 1, {"revision": rev}) for rev in revisions]), \
                        patch.object(feed.time, "sleep"):
                    passed, result, details = feed._reconcile_catalog_against_reference(client, Path(tmp), "project", "root", None,
                                                                                        max_409_retries=1)
                self.assertEqual(passed, recovery.endswith("succeeded"))
                self.assertEqual(details["initial_409"]["attempted_revision"], 10)
                self.assertEqual(details["cursor_recovery"], recovery)
                self.assertTrue(all(stream.closed for stream in bodies))
                self.assertEqual(client.driver.walk_catalog_index.call_count, len(revisions))

        with tempfile.TemporaryDirectory() as tmp, patch.object(feed, "wait_catalog_settled", return_value=(True, 1, {})):
            client = Mock()
            body = io.BytesIO(b'{"code":"invalid_cursor","message":"cursor_generation_expired"}')
            client.driver.walk_catalog_index.side_effect = HTTPError("loopback", 409, "wrong code", {}, body)
            with self.assertRaises(HTTPError):
                feed._reconcile_catalog_against_reference(client, Path(tmp), "project", "root", None)
            self.assertTrue(body.closed)
            client.driver.walk_catalog_index.assert_called_once()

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
