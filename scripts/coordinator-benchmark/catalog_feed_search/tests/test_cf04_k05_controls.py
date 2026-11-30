"""Observe K05 causal gates using small trees and explicit catalog transitions."""

from contextlib import redirect_stderr, redirect_stdout
import io
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from catalog_feed_search.families import cf04_k05 as k05


def _response(status, body=None):
    return SimpleNamespace(status=status, json_body=body)


def _catalog(revision, files, *, finished, bounded=0):
    return _response(200, {
        "revision": revision,
        "roots": [{"root_id": "root", "file_count": files}],
        "coverage": [{"root_id": "root", "discovery_complete": finished,
                      "state": "ready" if finished else "warming", "bounded_directories": bounded}],
    })


class TestK05CausalCoverage(unittest.TestCase):
    def test_in_walk_proof_requires_readable_catalog_snapshots_on_both_sides(self) -> None:
        for defect in (None, "unreadable catalog", "foreign query hit", "unsettled count", "wrong lookup root"):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                tree = Path(tmp) / "scale"
                shape = k05.write_scalefixture_tree(tree, 3)
                client = Mock(driver=Mock())
                client.create_project.return_value = {"id": "project", "roots": [{"id": "root"}]}
                during_browse = _catalog(3, 2, finished=False) if defect != "unreadable catalog" else _response(503)
                settled = _catalog(5, 2 if defect == "unsettled count" else 3, finished=True,
                                   bounded=1 if defect == "unsettled count" else 0)
                client.get_source_index.side_effect = [
                    _response(503), _catalog(1, 1, finished=False), during_browse,
                    _catalog(3, 2, finished=False), _catalog(4, 2, finished=False), settled,
                ]
                client.browse_dir.return_value = _response(200, {"entries": [{"name": "g000"}]})
                client.get_source_file.return_value = _response(200)
                client.get_source_storage.return_value = _response(200, {"state": "active"})
                client.driver.search_raw.return_value = {"hits": [{
                    "project_id": "foreign" if defect == "foreign query hit" else "other", "path": "ping.txt",
                }]}
                client.driver.file_lookup.return_value = {"matches": [{
                    "root_id": "foreign" if defect == "wrong lookup root" else "root",
                    "path": k05.scalefixture_path(0),
                }]}
                with patch.object(k05.threading.Event, "wait", return_value=False):
                    receipt = k05._run_k05_tree_instance(client, tree, "other", "other-root", name="scale 3",
                                                        selector={"seed": "fixed"}, shape=shape, settle_timeout_s=2)
                expected = {None: "PASS", "unreadable catalog": "UNKNOWN"}.get(defect, "DEFECT")
                self.assertEqual(receipt["verdict"], expected)
                self.assertEqual(receipt["work_counters_verdict"], "UNKNOWN")
                self.assertEqual(receipt["last_storage_summary"], {"state": "active"})
                self.assertEqual(receipt["file_count_progression_diagnostic"], [1, 2 if defect == "unsettled count" else 3])
                self.assertEqual(receipt["foreground_browse"]["causally_during_walk"], defect != "unreadable catalog")
                client.delete_project_async.assert_called_once()
                client.get_source_file.assert_called_once_with("other", "other-root", "ping.txt")
                if defect == "foreign query hit":
                    self.assertIn("other_project_unresponsive", {item["code"] for item in receipt["defects"]})
                if defect == "unsettled count":
                    self.assertEqual(receipt["settled_count_verdict"], "DEFECT")

    def test_suite_retains_cold_launches_and_the_cli_reports_unknown_and_defect_evidence(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, redirect_stdout(io.StringIO()):
            root = Path(tmp)
            out = root / "receipts"
            processes = []
            verdicts = iter(("PASS", "PASS", "DEFECT"))

            def launch(_engine, directory, **_kwargs):
                directory.mkdir()
                perf = directory / "performance.jsonl"
                perf.write_text('{"kind":"fixture counter"}\n')
                side = SimpleNamespace(
                    url="loopback", token="synthetic", config_dir=directory, perf_file=perf,
                    launch_receipt=lambda: {"pid": 1}, stop=Mock(),
                )
                processes.append(side)
                return side

            def run(_client, tree, project, rid, *, name, shape, **_kwargs):
                self.assertEqual((project, rid), ("other", "other-root"))
                self.assertEqual(len(list(tree.rglob("*.go"))) > 0, True)
                current = next(verdicts)
                return {"name": name, "verdict": current, "foreground_browse_verdict": current,
                        "other_project_verdict": current, "foreground_browse": {}, "other_project_probe": {},
                        "tree_shape": {"files": shape.files}}

            client = Mock()
            client.create_project.return_value = {"id": "other", "roots": [{"id": "other-root"}]}
            with patch.object(k05, "start_sidecar", side_effect=launch), \
                    patch.object(k05, "CF04SidecarClient", return_value=client), \
                    patch.object(k05, "wait_catalog_settled", side_effect=[(True, 1, {}), (False, 1, {}), (True, 1, {})]), \
                    patch.object(k05, "_run_k05_tree_instance", side_effect=run), \
                    patch.object(k05, "collect_run_provenance"), patch.object(k05, "finalize_family_evidence") as finalize:
                status = k05.main(["--engine-bin", "engine", "--d1-worktree", "product",
                                   "--out-dir", str(out), "--sizes", "2,3,2"])
            self.assertEqual(status, 1)
            self.assertEqual(len(processes), 3)
            for side in processes:
                side.stop.assert_called_once()
            report = json.loads((out / "k05_results.json").read_text())
            self.assertEqual((report["generated_passed"], report["generated_unknown"], report["generated_failed"]), (1, 1, 1))
            self.assertFalse(report["generated_results"][1]["other_project_ready_before_scale"])
            self.assertEqual(report["edges_failed"], 2)
            self.assertEqual(json.loads((out / "launch_receipt.json").read_text()), {"pid": 1})
            self.assertTrue((out / "performance.jsonl").is_file())
            finalize.assert_called_once()
        with redirect_stderr(io.StringIO()):
            for size in ("0", "", "bad", "1,,2"):
                with self.subTest(size=size), self.assertRaises(SystemExit) as failure:
                    k05.main(["--engine-bin", "engine", "--d1-worktree", "product", "--out-dir", "unused", "--sizes", size])
                self.assertEqual(failure.exception.code, 2)
