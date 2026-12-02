"""Contracts shared by the CF04 native benchmark entry points."""

from __future__ import annotations

from contextlib import closing
import io
import json
from pathlib import Path
import signal
import sqlite3
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, patch
import urllib.error
import urllib.parse

from catalog_feed_search.families import cf04_common as cf04


class TestSidecarLaunch(unittest.TestCase):
    def setUp(self) -> None:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.binary = self.root / "pw"
        self.binary.write_bytes(b"benchmark fixture binary")

    def test_launch_uses_an_isolated_profile_and_records_the_binary(self) -> None:
        work = self.root / "run"
        process = Mock(pid=1234)
        process.poll.return_value = None
        health = io.BytesIO(b'{"status":"ok"}')
        health.status = 200
        with (
            patch.object(cf04, "free_tcp_port", side_effect=[8787, 18341]),
            patch.object(cf04.subprocess, "Popen", return_value=process) as spawn,
            patch.object(cf04.urllib.request, "urlopen", return_value=health) as request,
        ):
            sidecar = cf04.start_sidecar(self.binary, work, cwd=self.root, extra_env={"LYCAON_LOG_LEVEL": "debug"})

        argv = spawn.call_args.args[0]
        options = spawn.call_args.kwargs
        self.assertEqual(argv, [str(self.binary), "serve", "--db", str(work / "config/store.db")])
        self.assertEqual(options["cwd"], str(self.root))
        self.assertEqual(options["env"]["LYCAON_ADDR"], "127.0.0.1:18341")
        self.assertEqual(options["env"]["LYCAON_CONFIG_DIR"], str(work / "config"))
        self.assertEqual(options["env"]["LYCAON_LLM_MOCK"], "1")
        self.assertEqual(options["env"]["LYCAON_LOG_LEVEL"], "debug")
        self.assertEqual(options["env"]["LYCAON_API_TOKEN"], sidecar.token)
        self.assertTrue(options["stderr"].closed)
        self.assertEqual(request.call_args.args[0].full_url, "http://127.0.0.1:18341/health")

        receipt = sidecar.launch_receipt()
        self.assertEqual(receipt["pid"], 1234)
        self.assertEqual(receipt["binary_sha256"], cf04.sha256_bytes(self.binary.read_bytes()))
        self.assertEqual(receipt["perf_file"], str(work / "logs/performance.jsonl"))
        self.assertNotIn("token", receipt)

        process.wait.side_effect = [
            subprocess.TimeoutExpired(argv, 10),
            subprocess.TimeoutExpired(argv, 3),
            -signal.SIGKILL,
        ]
        self.assertEqual(sidecar.stop(), -signal.SIGKILL)
        process.send_signal.assert_called_once_with(signal.SIGINT)
        process.terminate.assert_called_once_with()
        process.kill.assert_called_once_with()

    def test_startup_timeout_stops_the_owned_process(self) -> None:
        process = Mock(pid=1234)
        process.poll.return_value = None
        process.wait.return_value = -signal.SIGINT
        with (
            patch.object(cf04, "free_tcp_port", return_value=18341),
            patch.object(cf04.subprocess, "Popen", return_value=process),
            patch.object(cf04.urllib.request, "urlopen", side_effect=OSError("unready")),
            patch.object(cf04.time, "monotonic", side_effect=[0, 0, 1]),
            patch.object(cf04.threading, "Event"),
        ):
            with self.assertRaisesRegex(TimeoutError, "last_err=unready"):
                cf04.start_sidecar(self.binary, self.root / "timeout", ready_timeout_s=1)
        process.send_signal.assert_called_once_with(signal.SIGINT)
        process.wait.assert_called_once_with(timeout=10.0)
        process.kill.assert_not_called()

    def test_missing_binary_and_early_exit_are_distinct(self) -> None:
        with self.assertRaises(FileNotFoundError):
            cf04.start_sidecar(self.root / "missing", self.root / "unstarted")
        process = Mock(pid=1234, returncode=12)
        process.poll.return_value = 12
        with (
            patch.object(cf04, "free_tcp_port", return_value=18341),
            patch.object(cf04.subprocess, "Popen", return_value=process),
            patch.object(cf04.urllib.request, "urlopen") as request,
        ):
            with self.assertRaisesRegex(RuntimeError, "exited early .code=12."):
                cf04.start_sidecar(self.binary, self.root / "early-exit")
        request.assert_not_called()


class TestSidecarClient(unittest.TestCase):
    def test_success_and_rejected_route_replies_preserve_their_evidence(self) -> None:
        client = cf04.CF04SidecarClient("http://127.0.0.1:18341/", "native-fixture")
        response = io.BytesIO(b'{"roots":[{"id":"root"}]}')
        response.status = 201
        response.headers = {"X-Returned": "test"}
        with patch.object(cf04.urllib.request, "urlopen", return_value=response) as request:
            self.assertEqual(client.create_project([{"path": "/workspace"}]), {"roots": [{"id": "root"}]})
        request_arg = request.call_args.args[0]
        self.assertEqual(request_arg.full_url, "http://127.0.0.1:18341/v1/projects")
        self.assertEqual(request_arg.method, "POST")
        self.assertEqual(request_arg.headers["Authorization"], "Bearer native-fixture")
        self.assertEqual(json.loads(request_arg.data), {"roots": [{"path": "/workspace"}]})

        failure = urllib.error.HTTPError(
            "http://127.0.0.1:18341/v1/projects/p", 409, "conflict", {"Retry-After": "1"},
            io.BytesIO(b'{"code":"SOURCE_UNAVAILABLE"}'),
        )
        with patch.object(cf04.urllib.request, "urlopen", side_effect=failure):
            raw = client.get_source_workspace("p")
        self.assertEqual(raw.status, 409)
        self.assertEqual(raw.headers, {"retry-after": "1"})
        self.assertEqual(raw.json_body, {"code": "SOURCE_UNAVAILABLE"})

    def test_root_and_worker_selectors_reach_the_typed_routes(self) -> None:
        client = cf04.CF04SidecarClient("http://127.0.0.1:18341", "native-fixture")
        with patch.object(client, "raw_call") as call:
            client.attach_root("p", Path.cwd(), label="Sibling", is_primary=False)
            call.assert_called_once_with(
                "POST", "/v1/projects/p/roots", {"path": str(Path.cwd().resolve()), "label": "Sibling", "is_primary": False},
            )
            call.reset_mock()
            client.update_root("p", "root", label="Revised", is_primary=True)
            call.assert_called_once_with(
                "PATCH", "/v1/projects/p/roots/root", {"label": "Revised", "is_primary": True},
            )
            call.reset_mock()
            client.detach_root("p", "root", force=False)
            call.assert_called_once_with("DELETE", "/v1/projects/p/roots/root")
            call.reset_mock()
            client.get_source_file("p", "root with space", "src/a+b.go", worker_id="worker", include_deleted=True)
            path = call.call_args.args[1]
            self.assertEqual(urllib.parse.urlsplit(path).path, "/v1/projects/p/source")
            self.assertEqual(
                urllib.parse.parse_qs(urllib.parse.urlsplit(path).query),
                {"root_id": ["root with space"], "path": ["src/a+b.go"], "worker_id": ["worker"], "include_deleted": ["true"]},
            )
            call.reset_mock()
            client.browse_dir("p", "root", "src/pkg")
            self.assertEqual(urllib.parse.parse_qs(urllib.parse.urlsplit(call.call_args.args[1]).query), {"root_id": ["root"], "dir": ["src/pkg"]})
            call.reset_mock()
            client.delete_project_async("p", operation_id="removal")
            call.assert_called_once_with("POST", "/v1/projects/p/removals", {"operation_id": "removal", "force": True})


class TestSeededWorkerWorkspace(unittest.TestCase):
    def test_workspace_layout_and_retirement_agree_with_the_stored_worker(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            database = root / "store.db"
            primary = root / "primary"
            satellite = root / "satellite"
            with closing(sqlite3.connect(database)) as connection:
                connection.execute("""
                    CREATE TABLE worker_jobs (
                        id TEXT PRIMARY KEY, project_id TEXT, workspace_root_id TEXT, workspace_path TEXT,
                        workspace_key TEXT, agent_type TEXT, status TEXT, prompt TEXT, brief TEXT, scope_json TEXT,
                        created_at TEXT, workspace_relpath TEXT, merge_status TEXT
                    )
                """)
            common = dict(db_path=database, project_id="project", primary_root_id="chosen", primary_root_path=primary)
            single = cf04.seed_worker_branch_in_db(**common, worker_id="single", branch_files_by_root={"chosen": {"doc.md": b"one"}})
            self.assertEqual(single, root / "worker-branches/single")
            self.assertEqual((single / "doc.md").read_bytes(), b"one")
            metadata = json.loads((single.with_suffix(".meta") / "state.json").read_text())
            self.assertEqual(metadata["roots"][0]["id"], "chosen")
            self.assertTrue(metadata["snapshot_complete"])

            roots = [{"id": "chosen", "path": str(primary)}, {"id": "shared", "path": str(satellite)}]
            multi = cf04.seed_worker_branch_in_db(
                **common, worker_id="multi", roots_meta=roots, branch_files_by_root={"shared": {"src/app.go": b"two"}},
            )
            self.assertTrue((multi / cf04.branch_dir_for_root_id("chosen")).is_dir())
            self.assertEqual((multi / cf04.branch_dir_for_root_id("shared") / "src/app.go").read_bytes(), b"two")
            self.assertIsNone(cf04.seed_worker_branch_in_db(**common, worker_id="retired", retired=True, merge_status="merged"))
            self.assertFalse((root / "worker-branches/retired").exists())

            with closing(sqlite3.connect(database)) as connection:
                workers = connection.execute(
                    "SELECT id, project_id, workspace_root_id, workspace_relpath, merge_status FROM worker_jobs ORDER BY id"
                ).fetchall()
            self.assertEqual(workers, [
                ("multi", "project", "chosen", "worker-branches/multi", "pending"),
                ("retired", "project", "chosen", "", "merged"),
                ("single", "project", "chosen", "worker-branches/single", "pending"),
            ])
