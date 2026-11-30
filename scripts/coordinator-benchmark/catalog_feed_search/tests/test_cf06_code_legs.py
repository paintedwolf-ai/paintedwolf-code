"""Control CF06 search replies while exercising the real fixture and receipt paths."""

from itertools import count
from pathlib import Path
import tempfile
import threading
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from catalog_feed_search.checker import ProductSearchAnswer, ScopedSearchHit
from catalog_feed_search.checker_types import DeclaredGap
from catalog_feed_search.families import cf06_code_legs as legs
from catalog_feed_search.queries import CodeQuerySpec
from catalog_feed_search.references import SearchHit


def _hit(path, root, line=1, *, leg="code"):
    return ScopedSearchHit(SearchHit(path, line, 1, 0, 1, "a", "alpha"), root_id=root, leg=leg)


def _matching_files(directory, query, **_):
    return {
        file.name for file in directory.glob("*.txt")
        if query.pattern in file.read_text()
    }


class CodeLegControls(unittest.TestCase):
    def test_s01_shrinks_one_replay_and_holds_multi_root_edge_to_distinct_root_ids(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            ids = count(1)
            projects = {}

            def attach(paths):
                pid = f"project-{next(ids)}"
                roots = [f"{pid}-root-{index}" for index in range(len(paths))]
                projects[pid] = (paths, roots)
                return pid, roots

            def reference(directory, _query, **_):
                name = next((p.relative_to(directory).as_posix() for p in directory.rglob("*.txt") if p.is_file()), None)
                if name is None:
                    return SimpleNamespace(hits=())
                sample = _hit(name, "").hit
                return SimpleNamespace(hits=(sample, sample))

            def search(query, *, origin_project_id, default_root_id, include=(), **_):
                dirs, roots = projects[origin_project_id]
                if dirs[0].name.startswith("s01_corpus") or dirs[0].name.startswith("s01_shrink"):
                    ref = reference(dirs[0], None)
                    found = [ScopedSearchHit(hit, default_root_id) for hit in ref.hits[:1]]
                    if dirs[0].name != "s01_corpus_01":
                        found.append(_hit("phantom.txt", default_root_id))
                elif len(roots) == 2:
                    found = [_hit("visible.txt", roots[0]), _hit("visible.txt", roots[0])]
                elif ".hidden/" in query or include:
                    found = [_hit(".hidden/secret.txt", default_root_id)]
                elif "path:crlf.txt" in query:
                    found = [_hit("crlf.txt", default_root_id, line=2)]
                elif "path:utf8bom.txt" in query:
                    found = [_hit("utf8bom.txt", default_root_id)]
                else:
                    found = [_hit("visible.txt", default_root_id)]
                found.append(_hit("non-code.txt", default_root_id, leg="symbol"))
                return ProductSearchAnswer(tuple(found))

            driver = SimpleNamespace(attach_project=attach, search=search)
            with patch.object(legs, "wait_for_catalog_ready"), \
                    patch.object(legs, "reference_search", side_effect=reference), \
                    patch.object(legs, "generate_s01_query", return_value=CodeQuerySpec(form="literal", pattern="alpha")):
                summary = legs.run_s01_sidecar(driver, root, instances=2, shrink_dir=root / "shrink")
            self.assertEqual((summary.executed, summary.passed, summary.failed), (2, 1, 1))
            self.assertEqual((summary.edges_passed, summary.edges_failed), (7, 1))
            self.assertEqual(summary.failures[-1]["edge"], "s01_8_multiroot_ids")
            self.assertEqual(summary.shrunk_files, ["S01_instance_0_shrunk.json"])
            self.assertTrue((root / "shrink" / summary.shrunk_files[0]).is_file())

    def test_s02_search_hit_cannot_replace_draft_custody_and_saved_control(self) -> None:
        for defect in (None, "wrong document", "write reached disk", "wrong draft", "missing saved result"):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                projects = {}
                requests = []
                generated_searches = []
                draft = "unsaved_draft_s02_token\n"

                def attach(paths):
                    pid = paths[0].name
                    projects[pid] = paths[0]
                    return pid, [f"{pid}-root"]

                def editor(request, body, *, method):
                    requests.append((request, body, method))
                    if body.get("client_id") == "cfs-driver" and method == "POST":
                        return {"id": "doc", "revision": 2, "crdt_update": "opened"}
                    if method == "PUT":
                        self.assertEqual(body["expected_revision"], 2)
                        self.assertEqual(body["content"], draft)
                        if defect == "write reached disk":
                            (root / "s02_edges" / "draft_target.txt").write_text(draft)
                        return {"id": "doc", "revision": 3, "dirty": True, "crdt_update": "updated"}
                    return {"id": "other-doc" if defect == "wrong document" else "doc", "revision": 3,
                            "project_id": "s02_edges", "root_id": "s02_edges-root", "path": "draft_target.txt",
                            "dirty": True, "crdt_update": "reread"}

                def search(query, *, default_root_id, origin_project_id, **_):
                    if origin_project_id != "s02_edges":
                        generated_searches.append(query)
                        if len(generated_searches) == 1:
                            return ProductSearchAnswer((_hit("generated.txt", default_root_id),))
                        if len(generated_searches) == 2:
                            return ProductSearchAnswer((), (DeclaredGap(reason="time_budget", leg="code"),))
                        return ProductSearchAnswer(())
                    if query.endswith("saved_s02_positive_control"):
                        result = "false-positive.txt" if defect == "missing saved result" else "saved_control.txt"
                    elif query.endswith(draft.strip()):
                        result = "draft_target.txt"
                    else:
                        result = "live.txt"
                        if not query.endswith("before_edit_token"):
                            token = query.split()[-1]
                            self.assertIn(token, (projects[origin_project_id] / result).read_text())
                    return ProductSearchAnswer((_hit(result, default_root_id),))

                def decode(encoded, *, base_update_b64=""):
                    self.assertEqual(base_update_b64, "opened" if encoded == "updated" else "")
                    text = "other text" if defect == "wrong draft" and encoded == "reread" else draft
                    return text, "controlled codec", None

                driver = SimpleNamespace(attach_project=attach, search=search, _transport=SimpleNamespace(request=editor))
                ref = SimpleNamespace(matched_files=lambda: {"generated.txt"})
                with patch.object(legs, "wait_for_catalog_ready"), patch.object(legs, "reference_search", return_value=ref), \
                        patch.object(legs, "_decode_editor_crdt_text", side_effect=decode):
                    summary = legs.run_s02_sidecar(driver, root, instances=3)
                self.assertEqual((summary.executed, summary.passed, summary.failed), (3, 2, 1))
                self.assertEqual(summary.gap_counts, {"time_budget": 1})
                self.assertEqual(summary.edges_passed, 3 if defect is None else 2)
                self.assertEqual(len(requests), 3)
                if defect is not None:
                    names = {"wrong document": "document_reopened", "write reached disk": "disk_unchanged",
                             "wrong draft": "draft_text_decoded", "missing saved result": "saved_control_found"}
                    self.assertFalse(summary.failures[-1]["witnesses"][names[defect]])
                    self.assertTrue(summary.failures[-1]["witnesses"]["draft_found"])

    def test_s03_writer_really_changes_membership_and_stale_claims_fail_despite_a_gap(self) -> None:
        event = threading.Event()
        callbacks = []
        stable_count = 0
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            tree = root / "s03_live_tree"

            def thread(*, target, daemon):
                self.assertTrue(daemon)
                return SimpleNamespace(start=lambda: callbacks.append(target), join=Mock())

            def reference(directory, query, **kwargs):
                files = _matching_files(directory, query, **kwargs)
                return SimpleNamespace(matched_files=lambda: files)

            def search(query, *, default_root_id, **_):
                nonlocal stable_count
                needle = query.split()[-1]
                gaps = ()
                if needle == "base_alpha":
                    stable_count += 1
                if needle == "moving_token" and not event.is_set():
                    self.assertNotIn("moving_token", (tree / "doc_01.txt").read_text())
                    callbacks[0]()
                    self.assertIn("moving_token", (tree / "doc_01.txt").read_text())
                paths = set(_matching_files(tree, CodeQuerySpec(pattern=needle, form="literal")))
                if needle == "base_alpha" and stable_count == 2:
                    paths.add("stale.txt")
                    gaps = (DeclaredGap(reason="catalog_refreshing", leg="code"),)
                if needle == "base_alpha" and stable_count >= 3:
                    paths.remove("doc_00.txt")
                    if stable_count == 3:
                        gaps = (DeclaredGap(reason="catalog_refreshing", leg="code"),)
                if needle == "s03_brand_new_burst_token" and not paths:
                    paths.add("s03_edge_new.txt")
                    gaps = (DeclaredGap(reason="catalog_refreshing", leg="code"),)
                return ProductSearchAnswer(tuple(_hit(path, default_root_id) for path in sorted(paths)), gaps)

            driver = SimpleNamespace(attach_project=lambda _: ("project", ["root"]), search=search)
            with patch.object(legs, "wait_for_catalog_ready"), patch.object(legs, "reference_search", side_effect=reference), \
                    patch.object(legs.threading, "Thread", side_effect=thread), \
                    patch.object(legs.threading, "Event", return_value=event), \
                    patch.object(legs.time, "sleep", side_effect=lambda _: event.set()):
                summary = legs.run_s03_sidecar(driver, root, instances=4, searches_per_instance=2)
            self.assertEqual((summary.executed, summary.passed, summary.failed), (4, 2, 2))
            self.assertEqual(summary.gap_counts, {"catalog_refreshing": 1})
            self.assertEqual((summary.edges_passed, summary.edges_failed), (1, 1))
            self.assertEqual(summary.failures[0]["extra_stale_files"], ["stale.txt"])
            self.assertEqual(summary.failures[-1]["edge"], "s03_2_delete_and_search")
