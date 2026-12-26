"""Contracts shared by the CF04 native benchmark entry points."""

from __future__ import annotations

import io
import json
from pathlib import Path
import signal
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch
import urllib.error
import urllib.parse

from catalog_feed_search.families import cf04_common as cf04


class TestSidecarLaunch(unittest.TestCase):
    def setUp(self) -> None:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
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
            running, settled = (SimpleNamespace(status=200, json_body=body) for body in ({"operation_id": "running", "progress": {"phase": "preparing"}}, {"operation_id": "running", "root_state": "removed"}))
            call.side_effect = [running, running, settled]
            with patch.object(cf04.time, "sleep"):
                self.assertTrue(cf04.root_detached(client.detach_root("p", "root", force=False)))
            method, path, body = call.call_args_list[0].args
            self.assertEqual((method, path, body["root_id"], body["force"]), ("POST", "/v1/projects/p/removals", "root", False))
            self.assertEqual([item.args for item in call.call_args_list[1:]], [("GET", f"{path}/running")] * 2)
            for status in (204, 405, 500):
                call.side_effect = [SimpleNamespace(status=status, json_body={"root_state": "removed", "progress": {"phase": "chats"}})]
                self.assertFalse(cf04.root_detached(client.detach_root("p", "root")), status)
            with self.assertRaises(ValueError):
                client.detach_root("p", "")
            call.side_effect = None
            call.reset_mock()
            client.get_source_file("p", "root with space", "src/a+b.go", include_deleted=True)
            path = call.call_args.args[1]
            self.assertEqual(urllib.parse.urlsplit(path).path, "/v1/projects/p/source")
            self.assertEqual(
                urllib.parse.parse_qs(urllib.parse.urlsplit(path).query),
                {"root_id": ["root with space"], "path": ["src/a+b.go"], "include_deleted": ["true"]},
            )
            call.reset_mock()
            client.browse_dir("p", "root", "src/pkg")
            self.assertEqual(urllib.parse.parse_qs(urllib.parse.urlsplit(call.call_args.args[1]).query), {"root_id": ["root"], "dir": ["src/pkg"]})
            call.reset_mock()
            client.delete_project_async("p", operation_id="removal")
            call.assert_called_once_with("POST", "/v1/projects/p/removals", {"operation_id": "removal", "force": True})
