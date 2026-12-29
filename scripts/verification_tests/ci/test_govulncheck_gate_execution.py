"""Tests for scripts/govulncheck-gate.py verdict handling across package groups."""
from __future__ import annotations

import contextlib
import importlib.util
import io
import json
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[3]
SCRIPTS_DIR = ROOT / "scripts"
GATE_PATH = SCRIPTS_DIR / "govulncheck-gate.py"


def _load_gate():
    if str(SCRIPTS_DIR) not in sys.path:
        sys.path.insert(0, str(SCRIPTS_DIR))
    spec = importlib.util.spec_from_file_location("govulncheck_gate_under_test", GATE_PATH)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def _write_fake_govulncheck(directory: Path, responses: list[dict[str, object]]) -> Path:
    """Create a fake govulncheck executable returning scripted responses per invocation."""
    state_file = directory / "state.json"
    state_file.write_text(json.dumps({"index": 0, "responses": responses}), encoding="utf-8")
    script = directory / "fake-govulncheck"
    script.write_text(
        f"""#!{sys.executable}
import json, sys
from pathlib import Path

state_path = Path({str(state_file)!r})
state = json.loads(state_path.read_text(encoding="utf-8"))
idx = state["index"]
state["index"] = idx + 1
state_path.write_text(json.dumps(state), encoding="utf-8")
item = state["responses"][idx]
sys.stdout.write(item.get("stdout", ""))
sys.stderr.write(item.get("stderr", ""))
raise SystemExit(int(item.get("returncode", 0)))
""",
        encoding="utf-8",
    )
    script.chmod(script.stat().st_mode | stat.S_IXUSR)
    return script


class GovulncheckGateTests(unittest.TestCase):
    def _run_gate(
        self,
        responses: list[dict[str, object]],
        allowlist_yaml: str = "allowlist:\n",
    ) -> tuple[int, str, str]:
        gate = _load_gate()
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            fake_bin = _write_fake_govulncheck(tmp_path, responses)
            allowlist = tmp_path / "govulncheck-allowlist.yaml"
            allowlist.write_text(allowlist_yaml, encoding="utf-8")
            vulndb = tmp_path / "vulndb"
            (vulndb / "index").mkdir(parents=True)
            (vulndb / "index" / "modules.json").write_text("[]\n", encoding="utf-8")
            groups = [[f"./pkg/group{i}"] for i in range(len(responses))]

            stdout = io.StringIO()
            stderr = io.StringIO()
            with (
                patch.object(gate, "ROOT", tmp_path),
                patch.object(gate, "GO_DIR", tmp_path),
                patch.object(gate, "GOVULNCHECK", fake_bin),
                patch.object(gate, "ALLOWLIST", allowlist),
                patch.object(gate, "VULNDB", vulndb),
                patch.object(gate, "toolchain", return_value="go1.26.11"),
                patch.object(gate, "ensure", return_value=None),
                patch.object(gate, "cgo_analysis_environment", side_effect=lambda env, _: dict(env)),
                patch.object(gate, "package_groups", return_value=groups),
                patch.object(gate.subprocess, "check_output", return_value="/usr/local/go\n"),
                patch.object(
                    gate.subprocess,
                    "run",
                    return_value=subprocess.CompletedProcess(["go", "env", "GOOS"], 0, "linux\n", ""),
                ),
                patch.dict(os.environ, {"LYCAON_VULNDB": ""}, clear=False),
                contextlib.redirect_stdout(stdout),
                contextlib.redirect_stderr(stderr),
            ):
                code = gate.main()
            return code, stdout.getvalue(), stderr.getvalue()

    def test_clean_groups_pass(self) -> None:
        code, _, stderr = self._run_gate(
            [
                {"returncode": 0, "stdout": "No vulnerabilities found.\n"},
                {"returncode": 0, "stdout": "No vulnerabilities found.\n"},
            ]
        )
        self.assertEqual(code, 0)
        self.assertIn("no vulnerabilities", stderr)

    def test_found_unallowlisted_and_allowlisted(self) -> None:
        code, _, stderr = self._run_gate(
            [
                {"returncode": 0, "stdout": "No vulnerabilities found.\n"},
                {"returncode": 3, "stdout": "Vulnerability #1: GO-2026-9999\n  Some vuln\n"},
            ]
        )
        self.assertEqual(code, 1)
        self.assertIn("GO-2026-9999", stderr)

        allowlist = (
            "allowlist:\n"
            "  GO-2026-0001:\n"
            "    reason: reviewed false positive in test fixture\n"
        )
        code, _, stderr = self._run_gate(
            [
                {"returncode": 3, "stdout": "Vulnerability #1: GO-2026-0001\n"},
                {"returncode": 0, "stdout": "No vulnerabilities found.\n"},
            ],
            allowlist_yaml=allowlist,
        )
        self.assertEqual(code, 0)
        self.assertIn("GO-2026-0001 allowlisted", stderr)

    def test_tool_failure_propagates_returncode(self) -> None:
        code, _, _ = self._run_gate(
            [
                {"returncode": 0, "stdout": "No vulnerabilities found.\n"},
                {"returncode": 2, "stderr": "govulncheck: database read failed\n"},
            ]
        )
        self.assertEqual(code, 2)

    def test_exit_three_with_unparseable_output_fails_even_when_other_groups_clean(self) -> None:
        code, _, stderr = self._run_gate(
            [
                {"returncode": 0, "stdout": "No vulnerabilities found.\n"},
                {"returncode": 3, "stdout": "unexpected output format without advisory id\n"},
                {"returncode": 0, "stdout": "No vulnerabilities found.\n"},
            ]
        )
        self.assertEqual(code, 1)
        self.assertNotIn("no vulnerabilities", stderr)

    def test_exit_three_with_unparseable_output_fails_even_when_other_group_allowlisted(self) -> None:
        allowlist = (
            "allowlist:\n"
            "  GO-2026-0001:\n"
            "    reason: reviewed false positive in test fixture\n"
        )
        code, _, stderr = self._run_gate(
            [
                {"returncode": 3, "stdout": "Vulnerability #1: GO-2026-0001\n"},
                {"returncode": 3, "stdout": "unrecognized finding format\n"},
            ],
            allowlist_yaml=allowlist,
        )
        self.assertEqual(code, 1)
        self.assertNotIn("clean (", stderr)


if __name__ == "__main__":
    unittest.main()
