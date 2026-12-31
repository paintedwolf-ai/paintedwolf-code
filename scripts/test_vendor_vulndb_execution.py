import importlib.util
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

REPO_ROOT = Path(__file__).resolve().parent.parent


def load_vendor_vulndb():
    spec = importlib.util.spec_from_file_location("vendor_vulndb", REPO_ROOT / "scripts" / "vendor-vulndb.py")
    assert spec and spec.loader
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class TestVendorVulndbAndUpgradeCorpusBoot(unittest.TestCase):
    def test_refresh_keeps_existing_snapshot_when_write_fails(self):
        mod = load_vendor_vulndb()
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            vendor = base / "vulndb"
            provenance = base / "vulndb-provenance.json"
            (vendor / "index").mkdir(parents=True)
            (vendor / "ID").mkdir(parents=True)
            (vendor / "index" / "db.json").write_text('{"modified":"old"}\n', encoding="utf-8")
            (vendor / "ID" / "GO-0001.json").write_text('{"id":"GO-0001"}\n', encoding="utf-8")
            provenance.write_text('{"database_modified":"old"}\n', encoding="utf-8")

            modules_payload = json.dumps([
                {"path": m, "vulns": [{"id": "GO-9999"}]} for m in mod.GO_PSEUDO_MODULES
            ]).encode()
            db_payload = json.dumps({"modified": "new"}).encode()
            vulns_payload = json.dumps([{"id": "GO-9999", "modified": "new"}]).encode()
            entry_payload = json.dumps({"id": "GO-9999"}).encode()

            def fake_fetch(rel: str) -> bytes:
                if rel == "index/modules":
                    return modules_payload
                if rel == "index/db":
                    return db_payload
                if rel == "index/vulns":
                    return vulns_payload
                if rel == "ID/GO-9999":
                    return entry_payload
                raise AssertionError(f"unexpected fetch {rel}")

            real_write_json = mod.write_json
            calls = 0

            def failing_write_json(path: Path, value: object) -> None:
                nonlocal calls
                calls += 1
                if calls >= 2:
                    raise OSError("No space left on device")
                real_write_json(path, value)

            with (
                mock.patch.object(mod, "VENDOR", vendor),
                mock.patch.object(mod, "PROVENANCE", provenance),
                mock.patch.object(mod, "fetch", side_effect=fake_fetch),
                mock.patch.object(mod, "write_json", side_effect=failing_write_json),
            ):
                with self.assertRaises(OSError):
                    mod.refresh()

            # Old snapshot and provenance must remain completely intact.
            self.assertTrue((vendor / "index" / "db.json").is_file())
            self.assertEqual(json.loads((vendor / "index" / "db.json").read_text())["modified"], "old")
            self.assertTrue((vendor / "ID" / "GO-0001.json").is_file())
            self.assertEqual(json.loads(provenance.read_text())["database_modified"], "old")

    def test_upgrade_corpus_boot_stops_when_mktemp_fails_under_or(self):
        script = REPO_ROOT / "scripts" / "upgrade-corpus-boot.sh"
        with tempfile.TemporaryDirectory() as tmp:
            fixture = Path(tmp) / "fixture"
            fixture.mkdir()
            (fixture / "MANIFEST.json").write_text(
                json.dumps({"project_id": "p", "session_id": "s", "tool_result_message_id": "m"}),
                encoding="utf-8",
            )
            fake_bin = Path(tmp) / "bin"
            fake_bin.mkdir()
            marker = Path(tmp) / "mkdir-called"
            # Stub mktemp to fail and mkdir to record if boot_one tries to create /config.
            (fake_bin / "mktemp").write_text("#!/bin/sh\nexit 1\n", encoding="utf-8")
            (fake_bin / "mktemp").chmod(0o755)
            (fake_bin / "mkdir").write_text(
                f"#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"{marker}\"\nexit 1\n",
                encoding="utf-8",
            )
            (fake_bin / "mkdir").chmod(0o755)

            # Extract boot_one and invoke it on the left of || just like the main loop.
            cmd = (
                f'set -euo pipefail; '
                f'upgrade_install_child_cleanup() {{ :; }}; '
                f'binary_schema_version() {{ echo 1; }}; '
                f'ROOT="{REPO_ROOT}"; '
                f'eval "$(awk \'/^boot_one\\(\\) \\{{/ {{flag=1}} flag {{print}} /^\\}}$/ && flag {{exit}}\' "{script}")"; '
                f'PATH="{fake_bin}:$PATH"; '
                f'status=0; boot_one "{fixture}" || status=$?; '
                f'echo "STATUS=$status"'
            )
            proc = subprocess.run(["bash", "-c", cmd], capture_output=True, text=True, check=False)
            self.assertFalse(
                marker.exists(),
                f"boot_one continued after mktemp failure and invoked mkdir: {marker.read_text() if marker.exists() else ''}",
            )
            self.assertIn("STATUS=1", proc.stdout, f"stdout={proc.stdout!r} stderr={proc.stderr!r}")


if __name__ == "__main__":
    unittest.main()
