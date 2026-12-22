"""Drive CF06 file, symbol and query cases through controlled sidecar responses."""

import io
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch
from urllib.error import HTTPError

from catalog_feed_search.families import cf06_lookup_symbol_query as lookup
from catalog_feed_search.references import reference_file_lookup
from catalog_feed_search.seeds import BASE_SEED_PRIMARY


class TestCF06LookupControls(unittest.TestCase):
    def test_file_lookup_requires_bounded_highlights_and_retains_multi_root_scope(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            projects = {}
            calls = []

            def attach(roots):
                pid = f"project-{len(projects)}"
                projects[pid] = roots
                return pid, [f"{pid}-root-{i}" for i in range(len(roots))]

            def file_lookup(pid, query, *, root_id=None, limit):
                calls.append((pid, query, root_id, limit))
                if pid == "project-1":
                    self.assertIsNone(root_id)
                    self.assertTrue((projects[pid][1] / "second_unique.go").is_file())
                    return {"matches": [{"path": "second_unique.go"}]}
                self.assertEqual(root_id, "project-0-root-0")
                root = projects[pid][0]
                paths = sorted(p.relative_to(root).as_posix() for p in root.rglob("*") if p.is_file())
                if not query:
                    return {"matches": [{"path": path} for path in paths[:limit]]}
                query = query.removeprefix("ci/runner/checkout/")
                matches = [
                    {"path": hit.path, "root_id": root_id,
                     "highlights": [{"start": lo, "end": hi} for lo, hi in hit.matched_ranges]}
                    for hit in reference_file_lookup(paths, query)[:limit]
                ]
                if len(calls) == 1:
                    matches[0]["highlights"] = [{"start": 0, "end": len(matches[0]["path"]) + 1}]
                elif len(calls) == 2:
                    matches[0]["path"] = "unexpected/path"
                return {"matches": matches}

            driver = SimpleNamespace(attach_project=attach, file_lookup=file_lookup)
            with patch.object(lookup, "wait_for_catalog_ready"), \
                    patch.object(lookup, "generate_s04_lookup", return_value=SimpleNamespace(query_text="router")):
                summary = lookup.run_s04_sidecar(driver, Path(tmp), instances=3)
            self.assertEqual((summary.passed, summary.failed), (1, 2))
            self.assertEqual(summary.edges_passed, 5)
            self.assertIn("crossbar_target", [query for _, query, _, _ in calls])
            self.assertEqual(summary.failures[0]["reason"], "invalid scoped highlight ranges")
            self.assertEqual(summary.failures[1]["got"][0], "unexpected/path")

    def test_symbol_rename_requires_actual_symbol_identity_and_unreadable_sibling_is_restored(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            projects = {}
            _, declarations = lookup.generate_s05_corpus(
                BASE_SEED_PRIMARY, "S05", 0, languages=lookup.S05_LANGUAGES, declarations_per_language=6,
            )
            generated = 0

            def attach(roots):
                path = roots[0]
                projects[path.name] = path
                return path.name, [f"{path.name}-root"]

            def search(query, *, origin_project_id, **_):
                nonlocal generated
                project = origin_project_id
                needle = query.split()[-1]
                folder = projects[project]
                if project == "s05_symbols":
                    generated += 1
                    title = next((d.name for d in declarations if d.name.startswith(needle)), needle)
                    if generated == 1:
                        return {"hits": [{"path": "README.md", "title": title, "hit_kind": "symbol"}]}
                    if generated == 3:
                        return {"hits": [{"path": "a.go", "title": "Undeclared", "hit_kind": "symbol"}]}
                    return {"hits": [{"path": "a.go", "title": title, "hit_kind": "symbol"}]}
                if project == "s05_rename":
                    if needle not in (folder / "ren.go").read_text():
                        return {"hits": []}
                    return {"hits": [{"hit_kind": "symbol", "title": needle, "path": "ren.go",
                                      "project_id": project if needle == "OldSidecarSym" else "foreign"}]}
                if project == "s05_tiers":
                    return {"hits": [{"title": title} for title in
                                     ("cfg", "Cfg", "CfgLoader", "LoadCfg", "CacheFileGroup", "xcfgx")]}
                if project == "s05_md":
                    return {"hits": []}
                self.assertEqual(project, "s05_unreadable")
                self.assertEqual((folder / "bad.go").stat().st_mode & 0o777, 0)
                return {"hits": [{"title": "GoodSiblingSym"}]}

            driver = SimpleNamespace(attach_project=attach, search_raw=search)
            with patch.object(lookup, "wait_for_catalog_ready"):
                summary = lookup.run_s05_sidecar(driver, root, instances=3)
            self.assertEqual((summary.passed, summary.failed), (1, 2))
            self.assertEqual((summary.edges_passed, summary.edges_failed), (4, 1))
            self.assertEqual(summary.failures[-1]["edge"], "s05_1_rename")
            self.assertEqual((root / "s05_unreadable" / "bad.go").stat().st_mode & 0o777, 0o644)

    def test_query_language_accepts_only_the_typed_parser_error_for_400(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            controls = {
                "kind:bogus_value": (400, {"code": "search_query_invalid"}),
                "alpha kind:invalid_kind": (400, {"code": "other_bad_request"}),
                "kind:code kind:symbol": (409, {"code": "search_query_invalid"}),
            }
            streams = []

            def search(query, *, origin_project_id, limit, budget):
                self.assertEqual((origin_project_id, limit, budget), ("project", 10, "interactive"))
                if query.startswith("find "):
                    status, body = 503, {"code": "availability"}
                elif query in controls:
                    status, body = controls[query]
                else:
                    return {"hits": []}
                stream = io.BytesIO(json.dumps(body).encode())
                streams.append(stream)
                raise HTTPError("http://127.0.0.1:1", status, "", {}, stream)

            driver = SimpleNamespace(attach_project=lambda _: ("project", ["root"]), search_raw=search)
            with patch.object(lookup, "wait_for_catalog_ready"):
                summary = lookup.run_s06_sidecar(driver, Path(tmp), instances=len(lookup.S06_TEXT_KINDS))
            self.assertEqual((summary.passed, summary.failed), (len(lookup.S06_TEXT_KINDS) - 1, 1))
            self.assertEqual((summary.edges_passed, summary.edges_failed), (7, 3))
            reasons = [row["error"] for row in summary.failures]
            self.assertIn("expected typed search_query_invalid from HTTP 400", reasons)
            self.assertIn("expected HTTP 400, got 409", reasons)
            self.assertIn("expected HTTP 400 parse error, got 200", reasons)
            self.assertTrue(all(stream.closed for stream in streams))

    def test_page_cancel_and_export_require_observed_transport_and_stable_hit_identity(self) -> None:
        for defect in (None, "missing cancellation endpoint", "changed export ID"):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                projects = {}
                connection = Mock()

                def attach(paths):
                    prefix = paths[0].name[-1]
                    projects[prefix] = paths[0]
                    return prefix, [f"{prefix}-root"]

                def hits(project):
                    return [
                        {"path": f"{project}_{idx:02d}.txt", "hit_id": f"{project}-{idx}",
                         "line": 1, "hit_kind": "code", "project_id": project}
                        for idx in range(15)
                    ]

                def search(query, *, origin_project_id, limit, cursor=None, **_):
                    project = origin_project_id
                    selected = hits(project)
                    self.assertTrue((projects[project] / selected[0]["path"]).is_file())
                    if cursor and (project != "a" or cursor not in {"a-5", "a-10"}):
                        raise HTTPError("http://127.0.0.1:1", 400, "", {}, io.BytesIO(b"{}"))
                    if "shared_line" in query:
                        if query.endswith("shared_line_0"):
                            connection.close.assert_called_once()
                        return {"hits": [selected[int(query[-1])]]}
                    offset = int(cursor.split("-")[1]) if cursor else 0
                    return {"hits": selected[offset:offset + limit],
                            "next_cursor": f"{project}-{offset + limit}" if offset + limit < 15 else ""}

                def export(query, *, fmt, origin_project_id, case_sensitive=False):
                    selected = hits(origin_project_id)
                    if fmt == "csv":
                        if defect == "changed export ID":
                            selected[0]["hit_id"] = "wrong"
                        return "hit_id,path,line\n" + "".join(f'{row["hit_id"]},{row["path"]},1\n' for row in selected), {}
                    if "ALPHA_S07" in query:
                        self.assertTrue(case_sensitive)
                        selected = []
                    return "\n".join(json.dumps(row) for row in [{"_export_meta": {}}, *selected]), {}

                transport = SimpleNamespace(
                    _base_url="" if defect == "missing cancellation endpoint" else "http://127.0.0.1:1",
                    _token="isolated fixture",
                )
                driver = SimpleNamespace(attach_project=attach, search_raw=search, export_search=export, _transport=transport)
                with patch.object(lookup, "wait_for_catalog_ready"), \
                        patch.object(lookup.http.client, "HTTPConnection", return_value=connection):
                    summary = lookup.run_s07_sidecar(driver, root, instances=4)
                self.assertEqual(summary.passed, 3 if defect == "missing cancellation endpoint" else 4)
                self.assertEqual(summary.edges_passed, 3 if defect == "changed export ID" else 4)
                if defect == "missing cancellation endpoint":
                    connection.request.assert_not_called()
                    self.assertIn("cancellation witness", summary.failures[-1]["reason"])
                elif defect == "changed export ID":
                    self.assertEqual(summary.failures[-1]["edge"], "s07_2_export_csv_projection")
                else:
                    connection.request.assert_called_once()
                    self.assertEqual(connection.request.call_args.args, ("POST", "/v1/search"))
