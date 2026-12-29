"""Generation notices retain crate attribution and reject unknown licenses."""

import json
from pathlib import Path
import subprocess
import tempfile
import unittest


class GenerationNoticesTests(unittest.TestCase):
    def test_crate_attribution_and_unknown_license_refusal(self):
        module = Path(__file__).with_name("licenses-assemble.ts").resolve()
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            crates = root / "crates.json"
            program = root / "render.ts"
            program.write_text(
                "import {renderCratesFromJson} from " + json.dumps(str(module)) + ";\n"
                "console.log(renderCratesFromJson(process.argv[2], 'Generation engine', 'lycaon/internal/generation/native'));\n")
            for identifier, expected in [("MIT", 0), ("unknown", 1)]:
                crates.write_text(json.dumps({"licenses": [{"id": identifier, "text": "fixture license", "used_by": [
                    {"crate": {"name": "fixture-kernel", "version": "1.2.3"}}]}]}))
                result = subprocess.run(["bun", str(program), str(crates)], capture_output=True, text=True)
                self.assertEqual(result.returncode, expected, result.stderr)
                if expected == 0:
                    self.assertIn("Generation engine", result.stdout)
                    self.assertIn("fixture-kernel 1.2.3", result.stdout)
                    self.assertIn("fixture license", result.stdout)
                else:
                    self.assertIn("unclassifiable crate license", result.stderr)

    def test_go_override_prints_every_required_license_text_once(self):
        module = Path(__file__).with_name("licenses-assemble.ts").resolve()
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            csv_path = root / "go.csv"
            save_root = root / "go-save"
            save_root.mkdir()
            csv_path.write_text(
                "github.com/alecthomas/chroma/v2,https://github.com/alecthomas/chroma/v2,Unknown\n"
                "github.com/alecthomas/chroma/v2/formatters/svg,https://github.com/alecthomas/chroma/v2,Unknown\n"
            )
            program = root / "render_go.ts"
            program.write_text(
                "import {loadOverrides, renderGoSection} from " + json.dumps(str(module)) + ";\n"
                "console.log(renderGoSection(process.argv[2], process.argv[3], loadOverrides()));\n"
            )
            result = subprocess.run(["bun", str(program), str(csv_path), str(save_root)], capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("OFL-1.1", result.stdout)
            self.assertEqual(result.stdout.count("Reserved Font Arimo"), 1)
            self.assertEqual(result.stdout.count("Copyright (C) 2017 Alec Thomas"), 1)

    def test_go_override_fails_on_missing_license_file(self):
        module = Path(__file__).with_name("licenses-assemble.ts").resolve()
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            csv_path = root / "go.csv"
            save_root = root / "go-save"
            save_root.mkdir()
            csv_path.write_text("example.com/missing-mod,https://example.com/missing-mod,Unknown\n")
            program = root / "render_missing.ts"
            program.write_text(
                "import {renderGoSection} from " + json.dumps(str(module)) + ";\n"
                "const overrides = [{path_prefix: 'example.com/missing-mod', license: 'MIT', license_text_file: 'texts/does-not-exist.txt'}];\n"
                "console.log(renderGoSection(process.argv[2], process.argv[3], overrides));\n"
            )
            result = subprocess.run(["bun", str(program), str(csv_path), str(save_root)], capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("example.com/missing-mod", result.stderr)
            self.assertIn("texts/does-not-exist.txt", result.stderr)

    def test_go_override_deduplicates_per_module_prefix_not_globally(self):
        module = Path(__file__).with_name("licenses-assemble.ts").resolve()
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            csv_path = root / "go.csv"
            save_root = root / "go-save"
            save_root.mkdir()
            csv_path.write_text(
                "example.com/mod-a,https://example.com/mod-a,Unknown\n"
                "example.com/mod-a/sub,https://example.com/mod-a,Unknown\n"
                "example.com/mod-b,https://example.com/mod-b,Unknown\n"
            )
            program = root / "render_shared.ts"
            program.write_text(
                "import {renderGoSection} from " + json.dumps(str(module)) + ";\n"
                "const overrides = [\n"
                "  {path_prefix: 'example.com/mod-a', license: 'Apache-2.0', license_text_file: 'texts/Apache-2.0.txt'},\n"
                "  {path_prefix: 'example.com/mod-b', license: 'Apache-2.0', license_text_file: 'texts/Apache-2.0.txt'},\n"
                "];\n"
                "console.log(renderGoSection(process.argv[2], process.argv[3], overrides));\n"
            )
            result = subprocess.run(["bun", str(program), str(csv_path), str(save_root)], capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            # Each distinct module prefix gets the license text once (2 total, not 1 or 3).
            self.assertEqual(result.stdout.count("Version 2.0, January 2004"), 2)
