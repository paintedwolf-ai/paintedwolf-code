"""Keep release probe tier names aligned with the converter. Runtime tests verify the geometries."""
import json
from pathlib import Path
import unittest

import publish_bundle
from student_tiers import STUDENTS

ROOT = Path(__file__).resolve().parents[2]


class NativeTiers(unittest.TestCase):
    def test_each_backend_accepts_the_exported_tiers(self):
        declared = json.loads((ROOT / "scripts/generation/native_tiers.json").read_text())
        for backend in ("mlx", "vulkan"):
            self.assertCountEqual(declared[backend], STUDENTS.keys())
        self.assertCountEqual([tier.model for tier in STUDENTS.values()], publish_bundle.MODELS)
