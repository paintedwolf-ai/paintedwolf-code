"""Exercise the real sequence parser without acquiring the native seat."""
import json
import os
from pathlib import Path
import platform
import subprocess
import tempfile
import unittest

from keyboard_probe_build import build_probe


@unittest.skipUnless(platform.system() == "Darwin" and platform.machine() == "arm64",
                     "The native probe targets Apple Silicon macOS.")
class KeyboardProbeBuildTest(unittest.TestCase):
    def test_signed_probe_enforces_sequence_bounds(self):
        with tempfile.TemporaryDirectory(prefix="gnd-keyboard-probe-") as temporary:
            input_path = Path(temporary) / "sequence.json"
            staged = os.environ.get("PW_GND_KEYBOARD_PROBE_STAGE")
            binary = build_probe(Path(staged) if staged else Path(temporary))
            target = {"role": "AXLink", "name": "Read file"}
            cases = (
                ([{"key": "Tab", "untilFocus": target, "maxPresses": 24},
                  {"key": "Return", "requireFocus": target}], True),
                ([], False),
                ([{"key": "Command+Q"}], False),
                ([{"key": "Return", "untilFocus": target}], False),
                ([{"key": "Tab", "maxPresses": 2}], False),
                ([{"key": "Tab", "untilFocus": target, "maxPresses": 25}], False),
                ([{"key": "Tab", "untilFocus": target, "maxPresses": 22}] * 3, False),
            )
            for sequence, valid in cases:
                with self.subTest(sequence=sequence):
                    input_path.write_text(json.dumps(sequence), encoding="utf-8")
                    result = subprocess.run(
                        [str(binary), "--validate-sequence", str(input_path)],
                        capture_output=True, text=True, check=False,
                    )
                    self.assertEqual(result.returncode, 0 if valid else 1, result.stderr)
                    if valid:
                        self.assertEqual(result.stdout.strip(), str(len(sequence)))
                    else:
                        self.assertTrue(result.stderr.strip())
