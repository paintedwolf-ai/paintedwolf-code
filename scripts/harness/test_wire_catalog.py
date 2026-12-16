"""Exercise the harness from a controller tree with its own wire declarations."""

import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

from scripts.harness.wire_vocabularies import load_wire_enum_group, load_wire_enum_set


class HarnessWireCatalogTests(unittest.TestCase):
    def test_independent_controller_uses_only_its_staged_outcomes(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            harness = root / "scripts/harness"
            harness.mkdir(parents=True)
            for name in ("tool_outcomes.py", "wire_vocabularies.py"):
                shutil.copyfile(Path(__file__).with_name(name), harness / name)
            probe = """
import json, sys
sys.path.insert(0, sys.argv[1])
from scripts.harness.tool_outcomes import TOOL_RESULT_OUTCOMES, failed_tool_outcome
print(json.dumps({key: failed_tool_outcome(key) for key in TOOL_RESULT_OUTCOMES}))
"""
            command = [sys.executable, "-I", "-c", probe, str(root)]
            catalog = root / "schemas/wire_vocabularies.generated.json"
            catalog.parent.mkdir()
            self.assertNotEqual(subprocess.run(command, capture_output=True, timeout=30).returncode, 0)
            for failed in ("denied", "aborted"):
                entry = {"values": ["denied", "aborted"], "groups": {"unsuccessful": [failed]}}
                catalog.write_text(json.dumps({"vocabularies": {"ToolResultOutcome": entry}}), encoding="utf-8")
                result = subprocess.run(command, check=True, capture_output=True, text=True, timeout=30)
                self.assertEqual(json.loads(result.stdout), {key: key == failed for key in entry["values"]})

    def test_malformed_values_and_groups_are_rejected(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for index, invalid in enumerate((None, [], ["x", "x"], [1], [" x"], [""])):
                for field in ("values", "group"):
                    with self.subTest(field=field, invalid=invalid):
                        path = root / f"{field}-{index}.json"
                        entry = {"values": ["x"], "groups": {"active": ["x"]}}
                        if field == "values":
                            entry["values"] = invalid
                        else:
                            entry["groups"]["active"] = invalid
                        path.write_text(json.dumps({"vocabularies": {"Probe": entry}}), encoding="utf-8")
                        with self.assertRaises(ValueError):
                            load_wire_enum_group("Probe", "active", catalog_path=path)
                        if field == "values":
                            with self.assertRaises(ValueError):
                                load_wire_enum_set("Probe", catalog_path=path)
