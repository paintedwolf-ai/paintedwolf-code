"""The packaged macOS 26 icon catalog is the one compiled from the current Icon Composer source."""
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
TAURI = ROOT / "lycaon-den/src-tauri"
XCRUN = f"""#!{sys.executable}
import os, pathlib, sys
if os.environ["ICON_TEST_CATALOG"]:
    pathlib.Path(sys.argv[sys.argv.index("--compile") + 1], "Assets.car").write_text(os.environ["ICON_TEST_CATALOG"])
"""


def run(action, tauri, **environment):
    return subprocess.run([sys.executable, str(ROOT / "scripts/macos-build-tools/icon_catalog.py"), action, "--tauri-dir", str(tauri)],
                          env={**os.environ, **environment}, capture_output=True, text=True)


class IconCatalogTests(unittest.TestCase):
    def fixture(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        tauri = root / "src-tauri"
        shutil.copytree(TAURI / "icons", tauri / "icons")
        shutil.copyfile(TAURI / "tauri.conf.json", tauri / "tauri.conf.json")
        tools = root / "tools"
        tools.mkdir()
        (tools / "xcrun").write_text(XCRUN)
        (tools / "xcrun").chmod(0o755)
        return tauri, f"{tools}{os.pathsep}{os.environ['PATH']}"

    def test_the_shipped_catalog_belongs_to_the_shipped_source(self):
        result = run("check", TAURI)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_a_changed_source_is_stale_until_any_compiler_build_regenerates_it(self):
        tauri, path = self.fixture()
        ramp = tauri / "icons/icon.icon/Assets/ramp.svg"
        ramp.write_text(ramp.read_text().replace("<svg", "<svg data-revision='2'", 1))
        stale = run("check", tauri)
        self.assertNotEqual(stale.returncode, 0)
        self.assertIn("icon_catalog.py regenerate", stale.stderr)

        before = (tauri / "icons/Assets.car").read_bytes()
        self.assertNotEqual(run("regenerate", tauri, PATH=path, ICON_TEST_CATALOG="").returncode, 0)
        self.assertEqual((tauri / "icons/Assets.car").read_bytes(), before)
        self.assertNotEqual(run("check", tauri).returncode, 0)

        for catalog in ("built by one compiler", "built by another compiler"):
            with self.subTest(catalog=catalog):
                result = run("regenerate", tauri, PATH=path, ICON_TEST_CATALOG=catalog)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual((tauri / "icons/Assets.car").read_text(), catalog)
                self.assertEqual(run("check", tauri).returncode, 0)

    def test_a_catalog_that_is_replaced_or_not_packaged_is_refused(self):
        tauri, _ = self.fixture()
        config = tauri / "tauri.conf.json"
        original = config.read_text()
        config.write_text(original.replace('"icons/Assets.car",', "", 1))
        self.assertIn("does not ship", run("check", tauri).stderr)
        config.write_text(original)
        (tauri / "icons/Assets.car").write_bytes(b"another catalog")
        self.assertNotEqual(run("check", tauri).returncode, 0)


if __name__ == "__main__":
    unittest.main()
