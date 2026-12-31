"""Verify harness shell helpers parse top-level project IDs and encode paths as JSON."""

from __future__ import annotations

from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import threading
import unittest


HERE = Path(__file__).resolve().parent


def _path_without_jq(bin_dir: Path) -> str:
    """Build a PATH containing python3, curl, and standard tools but excluding jq."""
    for name in ("bash", "cat", "cp", "curl", "dirname", "head", "ln", "mkdir", "python3", "sed"):
        resolved = shutil.which(name)
        if resolved is None:
            continue
        link = bin_dir / name
        if not link.exists():
            link.symlink_to(resolved)
    return str(bin_dir)


class ProjectSeedScriptsTests(unittest.TestCase):
    def test_lib_json_field_reads_top_level_project_id_without_jq(self) -> None:
        with tempfile.TemporaryDirectory() as temporary:
            bin_dir = Path(temporary) / "bin"
            bin_dir.mkdir()
            env = {
                "PATH": _path_without_jq(bin_dir),
                "LYCAON_E2E_ADDR": "127.0.0.1:18991",
                "LYCAON_E2E_VITE_PORT": "19991",
                "LYCAON_E2E_TOKEN": "test-token",
            }
            payload = json.dumps({
                "id": "proj-top-level-123",
                "name": "Harness",
                "roots": [{"id": "root-nested-999", "path": "/tmp/example"}],
            })
            res = subprocess.run(
                [
                    "bash",
                    "-c",
                    'source "$1"; printf "%s" "$2" | _harness_json_field id',
                    "test-lib-json",
                    str(HERE / "lib.sh"),
                    payload,
                ],
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertEqual(res.stdout.strip(), "proj-top-level-123")

    def test_seed_hostile_project_encodes_path_json_and_reads_top_level_id(self) -> None:
        received: list[dict] = []

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                raw = self.rfile.read(length).decode("utf-8")
                body = json.loads(raw)
                received.append(body)
                response = json.dumps({
                    "id": "proj-hostile-alpha",
                    "name": body["name"],
                    "roots": [{"id": "root-child-omega", "path": body["roots"][0]["path"]}],
                }).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(response)))
                self.end_headers()
                self.wfile.write(response)

            def log_message(self, format: str, *args: object) -> None:  # noqa: A002
                return

        server = HTTPServer(("127.0.0.1", 0), Handler)
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            with tempfile.TemporaryDirectory() as temporary:
                root = Path(temporary)
                bin_dir = root / "bin"
                bin_dir.mkdir()
                # Include a double quote in the state path to prove JSON encoding is used.
                state_dir = root / 'state "quoted" dir'
                state_dir.mkdir()
                env = {
                    "PATH": _path_without_jq(bin_dir),
                    "LYCAON_E2E_STATE_DIR": str(state_dir),
                    "LYCAON_E2E_ADDR": f"127.0.0.1:{port}",
                    "LYCAON_E2E_VITE_PORT": "19992",
                    "LYCAON_E2E_TOKEN": "test-token",
                }
                res = subprocess.run(
                    ["bash", str(HERE / "seed-hostile-project.sh")],
                    env=env,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertEqual(len(received), 1)
                expected_path = str((state_dir / "hostile-project").resolve())
                self.assertEqual(received[0], {
                    "name": "Hostile",
                    "roots": [{"path": expected_path}],
                })
                first_line = res.stdout.splitlines()[0]
                self.assertEqual(first_line, f"hostile-project: id=proj-hostile-alpha path={expected_path}")
        finally:
            server.shutdown()
            server.server_close()


if __name__ == "__main__":
    unittest.main()
