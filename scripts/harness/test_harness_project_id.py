"""Tests top-level project ID parsing and JSON path encoding in harness shell scripts."""

import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest

HARNESS_DIR = Path(__file__).resolve().parent
REPO_ROOT = HARNESS_DIR.parents[1]


def _path_without_jq(bin_dir: Path) -> str:
    """Build a minimal PATH containing bash, python3, and coreutils, without jq."""
    for tool in ("bash", "cp", "dirname", "ln", "mkdir", "sed", "head", "cat", "rm", "chmod", "find", "date", "ps"):
        located = shutil.which(tool)
        if located:
            target = bin_dir / tool
            if not target.exists():
                target.symlink_to(located)
    py = bin_dir / "python3"
    if not py.exists():
        py.symlink_to(sys.executable)
    return str(bin_dir)


class HarnessProjectIDTests(unittest.TestCase):
    def test_lib_json_field_reads_top_level_id_without_jq(self):
        with tempfile.TemporaryDirectory(prefix="harness-lib-json.") as tmp:
            bin_dir = Path(tmp) / "bin"
            bin_dir.mkdir()
            env = {
                "PATH": _path_without_jq(bin_dir),
                "HOME": tmp,
                "LYCAON_E2E_ADDR": "127.0.0.1:18888",
                "LYCAON_E2E_VITE_PORT": "18889",
            }
            payload = json.dumps({
                "id": "proj-top-level-123",
                "name": "Harness",
                "roots": [{"id": "root-nested-999", "path": "/tmp/workspace"}],
            })
            script = f'source "{HARNESS_DIR / "lib.sh"}" && _harness_json_field id'
            proc = subprocess.run(
                ["bash", "-euo", "pipefail", "-c", script],
                input=payload,
                text=True,
                capture_output=True,
                env=env,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual(proc.stdout.strip(), "proj-top-level-123")

    def test_seed_hostile_project_reads_top_level_id_and_json_encodes_path_without_jq(self):
        with tempfile.TemporaryDirectory(prefix='harness-hostile-"quote".') as tmp:
            root = Path(tmp)
            bin_dir = root / "bin"
            bin_dir.mkdir()
            captured = root / "curl-body.json"
            fake_curl = bin_dir / "curl"
            fake_curl.write_text(
                "#!/usr/bin/env bash\n"
                "body=''\n"
                "while [[ $# -gt 0 ]]; do\n"
                "  if [[ \"$1\" == '-d' ]]; then body=\"$2\"; shift 2; else shift; fi\n"
                "done\n"
                f"printf '%s' \"$body\" > {json.dumps(str(captured))}\n"
                'printf \'%s\' \'{"id":"proj-hostile-42","name":"Hostile","roots":[{"id":"root-hostile-99","path":"/x"}]}\'\n'
            )
            fake_curl.chmod(fake_curl.stat().st_mode | stat.S_IXUSR)

            state_dir = root / 'state with "quotes" and \\slash'
            state_dir.mkdir()
            env = {
                "PATH": _path_without_jq(bin_dir),
                "HOME": tmp,
                "LYCAON_E2E_STATE_DIR": str(state_dir),
                "LYCAON_E2E_API_URL": "http://127.0.0.1:18888",
                "LYCAON_E2E_TOKEN": "test-token",
            }
            proc = subprocess.run(
                ["bash", str(HARNESS_DIR / "seed-hostile-project.sh")],
                text=True,
                capture_output=True,
                env=env,
                cwd=str(REPO_ROOT),
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            first_line = proc.stdout.splitlines()[0]
            self.assertIn("id=proj-hostile-42 ", first_line)
            self.assertNotIn("root-hostile-99", first_line)

            body = json.loads(captured.read_text())
            self.assertEqual(body["name"], "Hostile")
            expected_path = str((state_dir / "hostile-project").resolve())
            self.assertEqual(body["roots"], [{"path": expected_path}])


if __name__ == "__main__":
    unittest.main()
