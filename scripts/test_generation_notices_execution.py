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

    def _pinned_catalog_names(self, root_dir: Path) -> set[str]:
        program = root_dir / "list_pinned.ts"
        program.write_text(
            "import {readFileSync} from 'node:fs';\n"
            "import {join} from 'node:path';\n"
            "const root = process.argv[2];\n"
            "const bins = (Bun.YAML.parse(readFileSync(join(root, 'licensing/bundled-binaries.yaml'), 'utf8')) as {binaries?: Array<{name: string; pin?: unknown}>}).binaries ?? [];\n"
            "const rules = (Bun.YAML.parse(readFileSync(join(root, 'licensing/bundled-rules.yaml'), 'utf8')) as {rule_packs?: Array<{name: string; pin?: unknown}>}).rule_packs ?? [];\n"
            "const names = [...bins, ...rules].filter((e) => e.pin !== undefined && e.pin !== null).map((e) => e.name);\n"
            "console.log(JSON.stringify(names));\n"
        )
        result = subprocess.run(["bun", str(program), str(root_dir)], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        names = json.loads(result.stdout)
        self.assertGreater(len(names), 0, "expected at least one pinned catalog entry")
        return set(names)

    def test_every_pinned_entry_follows_pin_updates(self):
        import re

        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            og = self._copy_notice_inputs(root)
            catalog_pinned = self._pinned_catalog_names(root)
            baseline = self._run_catalog_render(root, og)
            self.assertEqual(baseline.returncode, 0, baseline.stderr)
            self.assertNotIn("{{pin:", baseline.stdout)

            # Verify every pinned entry dynamically by reading current pin values,
            # mutating every copied pin file, confirming each file changed, and
            # confirming the rendered notice contains every new value and drops every old one.
            replacements: list[tuple[str, str]] = []
            mutated_entries: set[str] = set()

            # 1. gitengine/pin.yaml: git, git-lfs, paintedwolf-git
            git_pin_path = root / "lycaon/config/gitengine/pin.yaml"
            git_pin_before = git_pin_path.read_text()
            old_git = re.search(r'^git_version:\s*"([^"]+)"', git_pin_before, re.M).group(1)
            old_lfs = re.search(r'^lfs_version:\s*"([^"]+)"', git_pin_before, re.M).group(1)
            old_pw_build = re.search(r'^\s+build:\s*"(paintedwolf\.[^"]+)"', git_pin_before, re.M).group(1)
            new_git, new_lfs, new_pw_build = "9.88.1", "9.77.2", "paintedwolf.99"
            git_pin_after = (
                git_pin_before
                .replace(f'git_version: "{old_git}"', f'git_version: "{new_git}"')
                .replace(f'lfs_version: "{old_lfs}"', f'lfs_version: "{new_lfs}"')
                .replace(f'build: "{old_pw_build}"', f'build: "{new_pw_build}"')
            )
            self.assertNotEqual(git_pin_after, git_pin_before)
            git_pin_path.write_text(git_pin_after)
            mutated_entries.update(["git", "git-lfs", "paintedwolf-git (Linux Git toolchain)"])
            replacements.extend([
                (f"### git {old_git}", f"### git {new_git}"),
                (f"### git-lfs {old_lfs}", f"### git-lfs {new_lfs}"),
                (f"### paintedwolf-git (Linux Git toolchain) {old_git}+{old_pw_build}",
                 f"### paintedwolf-git (Linux Git toolchain) {new_git}+{new_pw_build}"),
            ])

            # 2. ocrengine/pin.yaml: tesseract
            ocr_pin_path = root / "lycaon/config/runtime/ocrengine/pin.yaml"
            ocr_pin_before = ocr_pin_path.read_text()
            old_ocr_full = re.search(r'^engine_version:\s*"([^"]+)"', ocr_pin_before, re.M).group(1)
            old_tess = old_ocr_full.split("+")[0]
            new_tess = "9.66.0"
            ocr_pin_after = ocr_pin_before.replace(old_ocr_full, f"{new_tess}+paintedwolf.99")
            self.assertNotEqual(ocr_pin_after, ocr_pin_before)
            ocr_pin_path.write_text(ocr_pin_after)
            mutated_entries.add("tesseract")
            replacements.append((f"### tesseract {old_tess}", f"### tesseract {new_tess}"))

            # 3. chrome_pin.go: chrome-headless-shell
            chrome_pin_path = root / "lycaon/internal/browserengine/chrome_pin.go"
            chrome_before = chrome_pin_path.read_text()
            old_chrome = re.search(r'const\s+PinnedChromeHeadlessShell\s*=\s*"([^"]+)"', chrome_before).group(1)
            new_chrome = "999.0.9999.99"
            chrome_after = chrome_before.replace(f'"{old_chrome}"', f'"{new_chrome}"')
            self.assertNotEqual(chrome_after, chrome_before)
            chrome_pin_path.write_text(chrome_after)
            mutated_entries.add("chrome-headless-shell")
            replacements.append((f"### chrome-headless-shell {old_chrome}", f"### chrome-headless-shell {new_chrome}"))

            # 4. fonts/provenance.yaml: Inter and JetBrains Mono
            fonts_pin_path = root / "lycaon/internal/fonts/provenance.yaml"
            fonts_before = fonts_pin_path.read_text()
            old_inter = re.search(r'family:\s*Inter[\s\S]*?release:\s*v?([^\s]+)', fonts_before).group(1)
            old_jb = re.search(r'family:\s*JetBrains Mono[\s\S]*?release:\s*v?([^\s]+)', fonts_before).group(1)
            new_inter, new_jb = "99.1", "99.304"
            fonts_after = fonts_before.replace(f"release: v{old_inter}", f"release: v{new_inter}").replace(
                f"release: v{old_jb}", f"release: v{new_jb}"
            )
            self.assertNotEqual(fonts_after, fonts_before)
            fonts_pin_path.write_text(fonts_after)
            mutated_entries.update(["Inter", "JetBrains Mono"])
            replacements.extend([
                (f"### Inter {old_inter}", f"### Inter {new_inter}"),
                (f"### JetBrains Mono {old_jb}", f"### JetBrains Mono {new_jb}"),
            ])

            # 5. third_party/mlx/pin.json: MLX + both mlx-c shipments + gguflib/fmt/json/metal_cpp
            mlx_pin_path = root / "third_party/mlx/pin.json"
            mlx_before = mlx_pin_path.read_text()
            mlx_pin = json.loads(mlx_before)
            by_name = {s["name"]: s for s in mlx_pin["sources"]}
            old_mlx_ver = by_name["mlx"]["tag"].lstrip("v")
            old_mlx_commit = by_name["mlx"]["commit"]
            old_gen_mlxc = mlx_pin["mlx_sys_crate"]["mlx_c_commit"]
            old_bialy_mlxc = mlx_pin["bialy_mlx_sys_crate"]["mlx_c_commit"]
            old_gguf = by_name["gguflib"]["commit"]
            old_fmt = by_name["fmt"]["tag"]
            old_json_ver = by_name["json"]["tag"].lstrip("v")
            old_metal = by_name["metal_cpp"]["tag"]

            by_name["mlx"]["tag"] = "v9.39.9"
            by_name["mlx"]["commit"] = "1111111111111111111111111111111111111111"
            mlx_pin["mlx_sys_crate"]["mlx_c_commit"] = "2222222222222222222222222222222222222222"
            mlx_pin["bialy_mlx_sys_crate"]["mlx_c_commit"] = "3333333333333333333333333333333333333333"
            by_name["gguflib"]["commit"] = "4444444444444444444444444444444444444444"
            by_name["fmt"]["tag"] = "99.1.0"
            by_name["json"]["tag"] = "v99.11.3"
            by_name["metal_cpp"]["tag"] = "99"
            mlx_after = json.dumps(mlx_pin)
            self.assertNotEqual(mlx_after, mlx_before)
            mlx_pin_path.write_text(mlx_after)
            mutated_entries.add("MLX")
            replacements.extend([
                (f"### MLX {old_mlx_ver}", "### MLX 9.39.9"),
                (old_mlx_commit, "1111111111111111111111111111111111111111"),
                (f"mlx-c {old_gen_mlxc} (generation engine)",
                 "mlx-c 2222222222222222222222222222222222222222 (generation engine)"),
                (f"mlx-c {old_bialy_mlxc} (decision engine / bialy)",
                 "mlx-c 3333333333333333333333333333333333333333 (decision engine / bialy)"),
                (old_gguf, "4444444444444444444444444444444444444444"),
                (f"#### {{fmt}} {old_fmt}", "#### {fmt} 99.1.0"),
                (f"#### JSON for Modern C++ {old_json_ver}", "#### JSON for Modern C++ 99.11.3"),
                (f"#### metal-cpp {old_metal}", "#### metal-cpp 99"),
            ])

            # 6. decision-release.json: Laya multilingual checkpoint
            laya_pin_path = root / "lycaon/config/packs/painted-wolf/platform/host/decision-release.json"
            laya_before = laya_pin_path.read_text()
            laya_doc = json.loads(laya_before)
            old_laya_short = laya_doc["backbone"]["revision"][:12]
            new_laya_full = "5555555555555555555555555555555555555555"
            laya_doc["backbone"]["revision"] = new_laya_full
            laya_after = json.dumps(laya_doc)
            self.assertNotEqual(laya_after, laya_before)
            laya_pin_path.write_text(laya_after)
            mutated_entries.add("Laya multilingual checkpoint")
            replacements.append((f"### Laya multilingual checkpoint {old_laya_short}",
                                 f"### Laya multilingual checkpoint {new_laya_full[:12]}"))

            # 7. scripts/generation/sources.json: llama.cpp generation adapter
            llama_pin_path = root / "scripts/generation/sources.json"
            llama_before = llama_pin_path.read_text()
            llama_doc = json.loads(llama_before)
            old_llama = llama_doc["llama.cpp"]["revision"]
            new_llama = "6666666666666666666666666666666666666666"
            llama_doc["llama.cpp"]["revision"] = new_llama
            llama_after = json.dumps(llama_doc)
            self.assertNotEqual(llama_after, llama_before)
            llama_pin_path.write_text(llama_after)
            mutated_entries.add("llama.cpp generation adapter")
            replacements.append((old_llama, new_llama))

            # 8. kingfisher/manifest.yaml: Kingfisher secret definitions
            kf_pin_path = root / "lycaon/config/runtime/scanners/secret-rules/vendor/kingfisher/manifest.yaml"
            kf_before = kf_pin_path.read_text()
            old_kf = re.search(r'^\s+version:\s*(\S+)', kf_before, re.M).group(1)
            new_kf = "v9.999.0"
            kf_after = kf_before.replace(f"version: {old_kf}", f"version: {new_kf}")
            self.assertNotEqual(kf_after, kf_before)
            kf_pin_path.write_text(kf_after)
            mutated_entries.add("Kingfisher secret definitions")
            replacements.append((f"### Kingfisher secret definitions {old_kf}",
                                 f"### Kingfisher secret definitions {new_kf}"))

            self.assertEqual(
                mutated_entries,
                catalog_pinned,
                f"pinned catalog entries must match mutated entries; "
                f"missing={sorted(catalog_pinned - mutated_entries)}, "
                f"extra={sorted(mutated_entries - catalog_pinned)}",
            )

            updated = self._run_catalog_render(root, og)
            self.assertEqual(updated.returncode, 0, updated.stderr)
            self.assertNotIn("{{pin:", updated.stdout)
            for old_val, new_val in replacements:
                self.assertIn(old_val, baseline.stdout, f"baseline missing {old_val}")
                self.assertIn(new_val, updated.stdout, f"updated notice missing {new_val}")
                self.assertNotIn(old_val, updated.stdout, f"updated notice retained stale {old_val}")

    def test_binary_pin_combined_with_written_version_is_refused(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            og = self._copy_notice_inputs(root)
            binaries_path = root / "licensing/bundled-binaries.yaml"
            before = binaries_path.read_text()
            after = before.replace(
                "  - name: MLX\n    pin:\n",
                "  - name: MLX\n    version: \"0.0.0\"\n    pin:\n",
            )
            self.assertNotEqual(after, before)
            binaries_path.write_text(after)
            result = self._run_catalog_render(root, og)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("specifies both pin and explicit version/source", result.stderr)

    def test_missing_pin_file_is_refused(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            og = self._copy_notice_inputs(root)
            binaries_path = root / "licensing/bundled-binaries.yaml"
            before = binaries_path.read_text()
            after = before.replace("third_party/mlx/pin.json", "third_party/mlx/missing-pin.json")
            self.assertNotEqual(after, before)
            binaries_path.write_text(after)
            result = self._run_catalog_render(root, og)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("pin file does not exist", result.stderr)

    def test_rule_pack_pin_combined_with_written_version_is_refused(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            og = self._copy_notice_inputs(root)
            rules_path = root / "licensing/bundled-rules.yaml"
            before = rules_path.read_text()
            after = before.replace(
                "  - name: Kingfisher secret definitions\n    pin:\n",
                "  - name: Kingfisher secret definitions\n    version: v0.0.0\n    pin:\n",
            )
            self.assertNotEqual(after, before)
            rules_path.write_text(after)
            result = self._run_catalog_render(root, og)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("specifies both pin and explicit version/source_url", result.stderr)

    def test_chrome_pin_parser_ignores_commented_out_constants(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            og = self._copy_notice_inputs(root)
            chrome_pin_path = root / "lycaon/internal/browserengine/chrome_pin.go"
            before = chrome_pin_path.read_text()
            commented = (
                '// const PinnedChromeHeadlessShell = "0.0.0.1"\n'
                '/* const PinnedChromeHeadlessShell = "0.0.0.2" */\n'
                + before
            )
            chrome_pin_path.write_text(commented)
            result = self._run_catalog_render(root, og)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertNotIn("0.0.0.1", result.stdout)
            self.assertNotIn("0.0.0.2", result.stdout)

    def test_each_rust_crate_group_is_printed_under_its_own_heading(self):
        module = Path(__file__).with_name("licenses-assemble.ts").resolve()
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            og = self._copy_notice_inputs(root)
            go_csv = root / "go.csv"
            go_csv.write_text("example.com/mod,https://example.com/mod,MIT\n")
            go_save = root / "go-save"
            (go_save / "example.com/mod").mkdir(parents=True)
            (go_save / "example.com/mod/LICENSE").write_text("MIT fixture\n")
            npm_md = root / "npm.md"
            npm_md.write_text("## Den npm packages\n\n- fixture-npm 1.0.0 (MIT)\n")
            groups = [
                ("tauri", "tauri-only-crate", "## Rust crates (Tauri"),
                ("doc", "doccore-only-crate", "## Rust crates (Document core"),
                ("decide", "decide-only-crate", "## Rust crates (Decision engine"),
                ("gen", "gen-only-crate", "## Rust crates (Generation engine"),
            ]
            paths = {}
            for key, crate_name, _heading in groups:
                p = root / f"{key}.json"
                p.write_text(json.dumps({
                    "licenses": [{
                        "id": "MIT",
                        "text": f"license for {crate_name}",
                        "used_by": [{"crate": {"name": crate_name, "version": "1.0.0"}}],
                    }],
                }))
                paths[key] = p
            out = root / "THIRD_PARTY_NOTICES.md"
            result = subprocess.run(
                [
                    "bun", str(module),
                    "--go-csv", str(go_csv),
                    "--go-save", str(go_save),
                    "--npm-md", str(npm_md),
                    "--crates-json", str(paths["tauri"]),
                    "--document-crates-json", str(paths["doc"]),
                    "--decide-crates-json", str(paths["decide"]),
                    "--generation-crates-json", str(paths["gen"]),
                    "--opengrep-artifact", str(og),
                    "--out", str(out),
                ],
                capture_output=True,
                text=True,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            doc = out.read_text()
            sections = doc.split("\n## ")
            for _key, crate_name, heading in groups:
                matching = [s for s in sections if ("## " + s).startswith(heading)]
                self.assertEqual(len(matching), 1, f"expected heading {heading!r}")
                section_body = matching[0]
                self.assertIn(crate_name, section_body)
                for _other_key, other_crate, _other_heading in groups:
                    if other_crate != crate_name:
                        self.assertNotIn(other_crate, section_body)
