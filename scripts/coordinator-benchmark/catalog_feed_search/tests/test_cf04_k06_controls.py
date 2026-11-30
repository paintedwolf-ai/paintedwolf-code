"""Positive and negative controls for K06's root and worker evidence."""

from __future__ import annotations

from contextlib import closing, redirect_stdout
import io
import json
from pathlib import Path
import sqlite3
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from catalog_feed_search.families import cf04_k06 as k06
from catalog_feed_search.families.cf04_common import HTTPResponse, branch_dir_for_root_id, sha256_bytes


def reply(payload=None, status: int = 200, body: str = "") -> HTTPResponse:
    return HTTPResponse(status, body or json.dumps(payload), payload, {})


class K06Fixture:
    def __init__(self, root: Path, faults: frozenset[str]) -> None:
        self.root = root
        self.faults = faults
        self.roots: list[dict[str, object]] = []
        self.driver = object()
        self.removals: list[str] = []
        self.retired_reads = 0
        self.worker_reads = 0
        self.database = root / "store.db"
        with closing(sqlite3.connect(self.database)) as connection:
            connection.execute("""
                CREATE TABLE worker_jobs (
                    id TEXT PRIMARY KEY, project_id TEXT, workspace_root_id TEXT, workspace_path TEXT,
                    workspace_key TEXT, agent_type TEXT, status TEXT, prompt TEXT, brief TEXT, scope_json TEXT,
                    created_at TEXT, workspace_relpath TEXT, merge_status TEXT
                )
            """)

    def create_project(self, roots):
        self.roots = [{"id": "first", **roots[0]}]
        return {"id": "project", "roots": self.roots}

    def attach_root(self, project_id, path, *, label):
        if "attach" in self.faults:
            return reply({"code": "not_attached"}, 409)
        root_id = "second" if len(self.roots) == 1 else f"root-{len(self.roots) + 1}"
        self.roots.append({"id": root_id, "path": str(path), "label": label, "is_primary": False})
        return reply({"roots": self.roots}, 201)

    def update_root(self, project_id, root_id, **update):
        if "rename" in self.faults and "label" in update:
            return reply(status=409)
        roots = [dict(root) for root in self.roots]
        for row in roots:
            if row["id"] == root_id:
                row.update(update)
            elif update.get("is_primary"):
                row["is_primary"] = False
        if "swap-identity" in self.faults and update.get("is_primary"):
            roots[0]["id"] = "replacement"
        return reply({"roots": roots})

    def get_source_workspace(self, project_id):
        return reply({"roots": self.roots[:-1] if "workspace" in self.faults else self.roots})

    def raw_call(self, method, path, payload):
        if method != "POST" or payload["origin_project_id"] != "project":
            raise AssertionError("benchmark lost project attribution")
        root_ids = [root["id"] for root in self.roots]
        if path == "/v1/search":
            if "search" in self.faults:
                root_ids = ["foreign"]
            return reply({"hits": [{"root_id": root_id} for root_id in root_ids]})
        if path != "/v1/search/export" or payload["format"] != "jsonl":
            raise AssertionError("benchmark did not use the JSONL export route")
        if "export-malformed" in self.faults:
            return reply(body="warning text instead of JSONL")
        if "export-empty" in self.faults:
            return reply({"kind": "metadata"})
        if "export-foreign" in self.faults:
            root_ids = ["foreign"]
        return reply(body="\n".join(json.dumps({"root_id": root_id}) for root_id in root_ids))

    def get_source_file(self, project_id, root_id, relpath, *, worker_id=None):
        root = next(root for root in self.roots if root["id"] == root_id)
        data = (Path(root["path"]) / relpath).read_bytes()
        kind = "project"
        if worker_id is not None:
            with closing(sqlite3.connect(self.database)) as connection:
                record = connection.execute(
                    "SELECT workspace_relpath FROM worker_jobs WHERE id = ?", (worker_id,),
                ).fetchone()
            self.assert_seeded_worker(record, worker_id)
            if record[0]:
                self.worker_reads += 1
                if "worker" not in self.faults:
                    tree = self.root / record[0]
                    if len(self.roots) > 1:
                        tree = tree / branch_dir_for_root_id(root_id)
                    data = (tree / relpath).read_bytes()
                    kind = "worker"
            else:
                self.retired_reads += 1
                if "retired" in self.faults:
                    kind = "worker"
        actual_id = "foreign" if "file-identity" in self.faults else root_id
        return reply({
            "workspace_kind": kind, "root_id": actual_id, "workspace_id": f"workspace:{root_id}",
            "path": relpath, "sha256": sha256_bytes(data), "content": data.decode("utf-8"),
        })

    @staticmethod
    def assert_seeded_worker(record, worker_id):
        if record is None:
            raise AssertionError(f"worker {worker_id} was never seeded")

    def delete_project_async(self, project_id, *, operation_id):
        if not operation_id:
            raise AssertionError("benchmark cleanup has no operation identity")
        self.removals.append(project_id)
        return reply(status=202)


class TestK06Custody(unittest.TestCase):
    def run_scenario(self, faults: frozenset[str] = frozenset()):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            fixture = K06Fixture(root, faults)
            roots = []
            for name in ("primary", "secondary"):
                checkout = root / name
                checkout.mkdir()
                data = f"same token, distinct content in {name}".encode()
                (checkout / "target.txt").write_bytes(data)
                roots.append((name, checkout, data))
            with patch.object(k06, "wait_catalog_settled") as settled:
                result = k06._verify_k06_scenario(
                    fixture, fixture.database, root, name="controls", selector={"instance": 0},
                    root_dirs=roots, active_worker_count=1, rename_root_idx=1, swap_primary_idx=1,
                    check_retired_worker=True, search_token="token",
                )
            self.assertEqual(fixture.removals, ["project"])
            self.assertEqual(fixture.worker_reads, 1)
            self.assertEqual(fixture.retired_reads, 1)
            self.assertEqual(settled.call_count, 1 if "attach" in faults else 2)
            return result

    def test_root_and_branch_receipts_are_observed_independently(self):
        result = self.run_scenario()
        self.assertEqual(result["verdict"], "PASS")
        self.assertEqual(result["root_ids"], ["first", "second"])
        self.assertEqual(result["hit_root_ids"], ["first", "second"])
        self.assertEqual(result["export_root_ids"], ["first", "second"])
        self.assertEqual(result["worker_results"][0]["workspace_kind"], "worker")
        self.assertEqual(result["observations"][0]["code"], "retired_worker_raw_api_project_fallback")

    def test_missing_malformed_or_misattributed_evidence_is_a_defect(self):
        expectations = {
            "attach": "root_attach_failed",
            "rename": "root_rename_failed",
            "swap-identity": "root_id_changed_on_primary_swap",
            "workspace": "workspace_root_id_mismatch",
            "search": "search_hit_unknown_root_id",
            "export-empty": "export_root_evidence_missing",
            "export-malformed": "export_invalid_jsonl",
            "export-foreign": "export_unknown_root_id",
            "file-identity": "file_activation_root_id_mismatch",
            "worker": "worker_branch_read_mismatch",
            "retired": "retired_worker_invalid_200_response",
        }
        for fault, code in expectations.items():
            with self.subTest(fault=fault):
                result = self.run_scenario(frozenset({fault}))
                self.assertEqual(result["verdict"], "DEFECT")
                self.assertIn(code, {entry["code"] for entry in result["defects"]})


    def test_main_writes_evidence_and_returns_the_observed_verdict(self):
        for fail in (False, True):
            with self.subTest(fail=fail), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                binary = root / "pw"
                binary.write_bytes(b"fixture runtime")
                fixtures = []
                stopped = []

                def start(engine_bin, work_dir, *, cwd):
                    self.assertEqual((engine_bin, cwd), (binary, root))
                    work_dir.mkdir()
                    faults = frozenset({"export-empty"}) if fail else frozenset()
                    fixture = K06Fixture(work_dir, faults)
                    fixtures.append(fixture)
                    return SimpleNamespace(
                        url="http://127.0.0.1:1234", token="fixture", db_path=fixture.database,
                        launch_receipt=lambda: {"test_fixture": True},
                        stop=lambda: stopped.append(True),
                    )

                scenarios = [
                    k06.K06InstanceSpec(k06.ReplaySelector("fixture", "K06", 0), 3, 1, True, False, True, True, False),
                    k06.K06InstanceSpec(k06.ReplaySelector("fixture", "K06", 1), 3, 1, False, True, True, True, False),
                    k06.K06InstanceSpec(k06.ReplaySelector("fixture", "K06", 2), 2, 1, False, False, True, True, True),
                ]
                out_dir = root / "evidence"
                stream = io.StringIO()
                with (
                    patch.object(k06, "start_sidecar", side_effect=start),
                    patch.object(k06, "CF04SidecarClient", side_effect=lambda *_: fixtures[-1]),
                    patch.object(k06, "collect_run_provenance", return_value=SimpleNamespace(to_dict=lambda: {"test_fixture": True})),
                    patch.object(k06, "generate_k06_spec", side_effect=scenarios),
                    patch.object(k06, "wait_catalog_settled"),
                    redirect_stdout(stream),
                ):
                    code = k06.main([
                        "--engine-bin", str(binary), "--d1-worktree", str(root),
                        "--repo-root", str(root), "--out-dir", str(out_dir), "--seed", "fixture",
                        "--instances", "3",
                    ])
                self.assertEqual(code, 1 if fail else 0)
                self.assertEqual(stopped, [True])
                self.assertEqual(len(fixtures[0].removals), 8)
                self.assertEqual(fixtures[0].worker_reads, 5)
                self.assertEqual(fixtures[0].retired_reads, 2)
                self.assertFalse(fixtures[0].root.exists())
                report = json.loads((out_dir / "k06_results.json").read_text())
                self.assertEqual((report["generated_executed"], report["edges_executed"]), (3, 5))
                summary = json.loads(stream.getvalue())
                self.assertEqual(summary["generated_failed"] + summary["edges_failed"], 8 if fail else 0)
                manifest = json.loads((out_dir / "manifest.json").read_text())
                self.assertEqual(manifest["artifacts"]["k06_results"]["path"], "k06_results.json")
                self.assertIn("--instances", manifest["replay_command"])
                self.assertTrue((out_dir / "SHA256SUMS.txt").is_file())
                if fail:
                    first = json.loads((out_dir / "k06_shrunk_failure.json").read_text())
                    self.assertEqual(first["shrunk_minimal_repro"]["name"], "K06-inst-000")
                    self.assertEqual(manifest["summary"]["defect_counts"], {"export_root_evidence_missing": 8})
                else:
                    self.assertFalse((out_dir / "k06_shrunk_failure.json").exists())
