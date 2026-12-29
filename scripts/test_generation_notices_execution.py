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

    def _copy_notice_inputs(self, dst_root: Path):
        repo_root = Path(__file__).resolve().parent.parent
        files = [
            "licensing/bundled-binaries.yaml",
            "licensing/bundled-rules.yaml",
            "lycaon/config/runtime/scanners/bundled-manifest.yaml",
            "lycaon/config/gitengine/pin.yaml",
            "lycaon/config/runtime/ocrengine/pin.yaml",
            "lycaon/internal/browserengine/chrome_pin.go",
            "lycaon/internal/fonts/provenance.yaml",
            "third_party/mlx/pin.json",
            "lycaon/config/packs/painted-wolf/platform/host/decision-release.json",
            "scripts/generation/sources.json",
            "lycaon/config/runtime/scanners/secret-rules/vendor/kingfisher/manifest.yaml",
            "lycaon/config/runtime/scanners/secret-rules/vendor/kingfisher/LICENSE",
            "lycaon/config/runtime/scanners/secret-rules/vendor/kingfisher/NOTICE",
        ]
        for rel in files:
            src = repo_root / rel
            out = dst_root / rel
            out.parent.mkdir(parents=True, exist_ok=True)
            out.write_bytes(src.read_bytes())
        texts_src = repo_root / "licensing/texts"
        texts_dst = dst_root / "licensing/texts"
        texts_dst.mkdir(parents=True, exist_ok=True)
        for item in texts_src.iterdir():
            if item.is_file():
                (texts_dst / item.name).write_bytes(item.read_bytes())
        opengrep_dir = dst_root / "opengrep-artifact"
        opengrep_dir.mkdir(parents=True, exist_ok=True)
        manifest_text = (dst_root / "lycaon/config/runtime/scanners/bundled-manifest.yaml").read_text()
        opengrep_version = None
        for line in manifest_text.splitlines():
            stripped = line.strip()
            if stripped.startswith("version:"):
                opengrep_version = stripped.split(":", 1)[1].strip()
                break
        assert opengrep_version, "missing opengrep version in bundled-manifest.yaml"
        (opengrep_dir / "provenance.json").write_text(json.dumps({"version": opengrep_version}))
        (opengrep_dir / "LICENSE").write_text("LGPL-2.1 fixture\n")
        (opengrep_dir / "NOTICES-opengrep.md").write_text("# Opengrep notices\n")
        return opengrep_dir

    def _run_catalog_render(self, root_dir: Path, opengrep_dir: Path):
        module = Path(__file__).with_name("licenses-assemble.ts").resolve()
        program = root_dir / "render_catalog.ts"
        program.write_text(
            "import {loadCatalog, loadRuleCatalog, renderCatalog, renderRuleCatalog} from "
            + json.dumps(str(module)) + ";\n"
            "const root = process.argv[2];\n"
            "const og = process.argv[3];\n"
            "console.log(renderCatalog(loadCatalog(og, root), og, root));\n"
            "console.log(renderRuleCatalog(loadRuleCatalog(root), root));\n"
        )
        return subprocess.run(["bun", str(program), str(root_dir), str(opengrep_dir)], capture_output=True, text=True)

    def test_pinned_notices_follow_pin_updates_and_name_both_mlx_c_shipments(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            og = self._copy_notice_inputs(root)
            baseline = self._run_catalog_render(root, og)
            self.assertEqual(baseline.returncode, 0, baseline.stderr)
            self.assertIn("### MLX 0.32.4", baseline.stdout)
            self.assertIn("https://github.com/ml-explore/mlx/tree/36969c094354086e15d2a327a9c50feb20b9cf11", baseline.stdout)
            self.assertIn("### tesseract 5.5.5", baseline.stdout)
            self.assertIn("https://github.com/tesseract-ocr/tesseract/archive/refs/tags/5.5.5.tar.gz", baseline.stdout)
            self.assertIn("mlx-c c74db5307cc8ce122f48d97ef951b30578674e7f (generation engine)", baseline.stdout)
            self.assertIn("mlx-c a341b4925024b88b2c593468f16e12f5e17315da (decision engine / bialy)", baseline.stdout)
            self.assertIn("### Kingfisher secret definitions v1.110.0", baseline.stdout)
            self.assertNotIn("{{pin:", baseline.stdout)

            # Mutate versions in copied pin files and verify the rendered notice follows.
            mlx_pin_path = root / "third_party/mlx/pin.json"
            mlx_pin = json.loads(mlx_pin_path.read_text())
            mlx_pin["sources"][0]["tag"] = "v0.39.9"
            mlx_pin["sources"][0]["commit"] = "1111111111111111111111111111111111111111"
            mlx_pin["bialy_mlx_sys_crate"]["mlx_c_commit"] = "2222222222222222222222222222222222222222"
            mlx_pin_path.write_text(json.dumps(mlx_pin))

            ocr_pin_path = root / "lycaon/config/runtime/ocrengine/pin.yaml"
            ocr_pin_path.write_text(ocr_pin_path.read_text().replace("5.5.5+paintedwolf.2", "5.6.0+paintedwolf.1"))

            kf_pin_path = root / "lycaon/config/runtime/scanners/secret-rules/vendor/kingfisher/manifest.yaml"
            kf_pin_path.write_text(kf_pin_path.read_text().replace("v1.110.0", "v1.120.0"))

            updated = self._run_catalog_render(root, og)
            self.assertEqual(updated.returncode, 0, updated.stderr)
            self.assertIn("### MLX 0.39.9", updated.stdout)
            self.assertIn("https://github.com/ml-explore/mlx/tree/1111111111111111111111111111111111111111", updated.stdout)
            self.assertIn("mlx-c 2222222222222222222222222222222222222222 (decision engine / bialy)", updated.stdout)
            self.assertIn("### tesseract 5.6.0", updated.stdout)
            self.assertIn("https://github.com/tesseract-ocr/tesseract/archive/refs/tags/5.6.0.tar.gz", updated.stdout)
            self.assertIn("### Kingfisher secret definitions v1.120.0", updated.stdout)

    def test_pin_combined_with_written_version_or_missing_pin_is_refused(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            og = self._copy_notice_inputs(root)
            binaries_path = root / "licensing/bundled-binaries.yaml"
            original_binaries = binaries_path.read_text()

            # Combining pin and explicit version must be refused.
            binaries_path.write_text(
                original_binaries.replace(
                    "  - name: MLX\n    pin:\n",
                    "  - name: MLX\n    version: \"0.32.2\"\n    pin:\n",
                )
            )
            duplicated = self._run_catalog_render(root, og)
            self.assertNotEqual(duplicated.returncode, 0)
            self.assertIn("specifies both pin and explicit version/source", duplicated.stderr)

            # Named pin file that does not exist must be refused.
            binaries_path.write_text(
                original_binaries.replace("third_party/mlx/pin.json", "third_party/mlx/missing-pin.json")
            )
            missing = self._run_catalog_render(root, og)
            self.assertNotEqual(missing.returncode, 0)
            self.assertIn("pin file does not exist", missing.stderr)

            # Same refusal for bundled-rules.yaml when pin is combined with explicit version.
            binaries_path.write_text(original_binaries)
            rules_path = root / "licensing/bundled-rules.yaml"
            rules_path.write_text(
                rules_path.read_text().replace(
                    "  - name: Kingfisher secret definitions\n    pin:\n",
                    "  - name: Kingfisher secret definitions\n    version: v1.110.0\n    pin:\n",
                )
            )
            dup_rule = self._run_catalog_render(root, og)
            self.assertNotEqual(dup_rule.returncode, 0)
            self.assertIn("specifies both pin and explicit version/source_url", dup_rule.stderr)
