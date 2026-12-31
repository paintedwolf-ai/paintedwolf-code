"""CMake consumes checksummed repository sources before FetchContent can fetch."""

import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
TOOLCHAIN = ROOT / "scripts/toolchain/mlx-offline.cmake"


class MLXOfflineSource(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        toolchain = self.root / "scripts/toolchain/mlx-offline.cmake"
        toolchain.parent.mkdir(parents=True)
        shutil.copyfile(TOOLCHAIN, toolchain)
        self.vendor = self.root / "third_party/mlx"
        self.vendor.mkdir(parents=True)
        self.crate = self.root / "mlx-sys"
        self.source = self.crate / "src/mlx-c"
        (self.source / "mlx/c").mkdir(parents=True)
        (self.source / "mlx/c/array.h").touch()
        (self.crate / "Cargo.toml").write_text('[package]\nname = "mlx-sys"\nversion = "0.6.0"\n')
        (self.source / "CMakeLists.txt").write_text('FetchContent_Declare(mlx GIT_TAG v0.32.2)\n')
        archive = self.vendor / "source.tar.gz"
        with tarfile.open(archive, "w:gz") as packed:
            entry = tarfile.TarInfo("mlx-source/CMakeLists.txt")
            body = b"# Pinned source fixture\n"
            entry.size = len(body)
            packed.addfile(entry, io.BytesIO(body))
        self.pin = {"mlx_sys_version": "0.6.0", "sources": [
            {"name": "mlx", "archive": archive.name, "sha256": hashlib.sha256(archive.read_bytes()).hexdigest(),
             "directory": "mlx-source", "tag": "v0.32.2"}]}
        self.script = self.root / "check.cmake"
        self.script.write_text(f'set(CMAKE_CURRENT_SOURCE_DIR "{self.source}")\n'
                               f'set(CMAKE_BINARY_DIR "{self.root / "build"}")\n'
                               'set(CMAKE_HOST_APPLE "${PW_TEST_APPLE}")\n'
                               f'include("{toolchain}")\n'
                               'if(CMAKE_HOST_APPLE)\n'
                               '  if(NOT FETCHCONTENT_FULLY_DISCONNECTED OR NOT EXISTS "${FETCHCONTENT_SOURCE_DIR_MLX}/CMakeLists.txt")\n'
                               '    message(FATAL_ERROR "offline source was not selected")\n'
                               '  endif()\n'
                               'endif()\n')

    def run_cmake(self, apple=True, sys_variant=None):
        (self.vendor / "pin.json").write_text(json.dumps(self.pin))
        args = ["cmake", f"-DPW_TEST_APPLE={'ON' if apple else 'OFF'}",
                f"-DCMAKE_CURRENT_SOURCE_DIR={self.source}",
                f"-DCMAKE_BINARY_DIR={self.root / 'build'}"]
        if sys_variant is not None:
            args.append(f"-DPW_MLX_SYS_VARIANT={sys_variant}")
        return subprocess.run([*args, "-P", str(self.script)], text=True, capture_output=True)

    def test_verified_source_is_selected_with_fetching_disconnected(self):
        result = self.run_cmake()
        self.assertEqual(result.returncode, 0, result.stderr)

    def add_patch(self):
        patch = self.vendor / "attention.patch"
        patch.write_text("--- a/CMakeLists.txt\n+++ b/CMakeLists.txt\n@@ -1 +1 @@\n"
                         "-# Pinned source fixture\n+# Patched source fixture\n")
        self.pin["sources"][0]["patch"] = {
            "file": patch.name, "sha256": hashlib.sha256(patch.read_bytes()).hexdigest()}
        return patch

    def test_verified_patch_is_applied_once_to_a_distinct_source(self):
        self.assertEqual(self.run_cmake().returncode, 0)
        self.add_patch()
        for _ in range(2):
            result = self.run_cmake()
            self.assertEqual(result.returncode, 0, result.stderr)
        sources = list((self.root / "build/paintedwolf-sources").glob("*/mlx-source/CMakeLists.txt"))
        self.assertEqual(sorted(p.read_text() for p in sources),
                         ["# Patched source fixture\n", "# Pinned source fixture\n"])

    def test_changed_patch_is_refused(self):
        self.add_patch().write_text("different patch")
        result = self.run_cmake()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("MLX_PATCH_DIGEST_MISMATCH", result.stderr)

    def test_missing_patch_is_refused(self):
        self.add_patch().unlink()
        result = self.run_cmake()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("MLX_PATCH_MISSING", result.stderr)

    def test_invalid_patch_is_not_published(self):
        patch = self.add_patch()
        patch.write_text(patch.read_text().replace("-# Pinned source fixture", "-# Wrong source"))
        pin = self.pin["sources"][0]
        pin["patch"]["sha256"] = hashlib.sha256(patch.read_bytes()).hexdigest()
        result = self.run_cmake()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("MLX_PATCH_INVALID", result.stderr)
        published = self.root / "build/paintedwolf-sources" / (pin["sha256"] + "-" + pin["patch"]["sha256"])
        self.assertFalse(published.exists())

    def test_changed_archive_is_refused_before_any_fetch(self):
        (self.vendor / "source.tar.gz").write_bytes(b"wrong source")
        result = self.run_cmake()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("MLX_SOURCE_DIGEST_MISMATCH", result.stderr)

    def test_missing_archive_is_refused_before_any_fetch(self):
        (self.vendor / "source.tar.gz").unlink()
        result = self.run_cmake()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("MLX_SOURCE_MISSING", result.stderr)

    def test_bialy_and_native_generation_require_their_separately_pinned_crate(self):
        self.pin["bialy_mlx_sys_crate"] = {"version": "0.7.0"}
        manifest = self.crate / "Cargo.toml"
        for version, variant in (("0.6.0", None), ("0.7.0", "bialy")):
            manifest.write_text(f'[package]\nname = "mlx-sys"\nversion = "{version}"\n')
            accepted = self.run_cmake(sys_variant=variant)
            self.assertEqual(accepted.returncode, 0, accepted.stderr)
            mismatch = "bialy" if variant is None else None
            rejected = self.run_cmake(sys_variant=mismatch)
            self.assertNotEqual(rejected.returncode, 0, rejected.stderr)
            self.assertIn("MLX_SOURCE_PIN_MISMATCH", rejected.stderr)

    def test_upstream_cpp_tag_change_requires_reviewing_pin(self):
        self.pin["sources"][0]["tag"] = "v0.33.0"
        result = self.run_cmake()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("MLX_SOURCE_PIN_MISMATCH", result.stderr)

    def test_commented_git_tag_does_not_satisfy_mlx_pin(self):
        (self.source / "CMakeLists.txt").write_text("# FetchContent_Declare(mlx GIT_TAG v0.32.2)\n")
        commented = self.run_cmake()
        self.assertNotEqual(commented.returncode, 0, commented.stderr)
        self.assertIn("MLX_SOURCE_PIN_MISMATCH", commented.stderr)

    def test_bracket_comment_does_not_hide_mismatched_mlx_tag(self):
        for opener, closer in (("#[[", "]]"), ("#[=[", "]=]")):
            (self.source / "CMakeLists.txt").write_text(
                f"{opener}\nFetchContent_Declare(mlx GIT_TAG v0.32.2)\n{closer}\n"
                "FetchContent_Declare(mlx GIT_TAG v0.99.0)\n"
            )
            rejected = self.run_cmake()
            self.assertNotEqual(rejected.returncode, 0, rejected.stderr)
            self.assertIn("MLX_SOURCE_PIN_MISMATCH", rejected.stderr)

        (self.source / "CMakeLists.txt").write_text(
            "#[[FetchContent_Declare(mlx GIT_TAG v0.99.0)]]\n"
            "FetchContent_Declare(mlx GIT_TAG v0.32.2)\n"
        )
        accepted = self.run_cmake()
        self.assertEqual(accepted.returncode, 0, accepted.stderr)

    def test_inactive_if_block_does_not_hide_mismatched_mlx_tag(self):
        (self.source / "CMakeLists.txt").write_text(
            "if(FALSE)\n"
            "  FetchContent_Declare(mlx GIT_TAG v0.32.2)\n"
            "endif()\n"
            "FetchContent_Declare(mlx GIT_TAG v0.99.0)\n"
        )
        rejected = self.run_cmake()
        self.assertNotEqual(rejected.returncode, 0, rejected.stderr)
        self.assertIn("MLX_SOURCE_PIN_MISMATCH", rejected.stderr)

        (self.source / "CMakeLists.txt").write_text(
            "if(FALSE)\n"
            "  FetchContent_Declare(mlx GIT_TAG v0.32.2)\n"
            "endif()\n"
        )
        only_dead = self.run_cmake()
        self.assertNotEqual(only_dead.returncode, 0, only_dead.stderr)
        self.assertIn("MLX_SOURCE_PIN_MISMATCH", only_dead.stderr)

        (self.source / "CMakeLists.txt").write_text(
            "if(FALSE)\n"
            "  FetchContent_Declare(mlx GIT_TAG v0.99.0)\n"
            "else()\n"
            "  FetchContent_Declare(mlx GIT_TAG v0.32.2)\n"
            "endif()\n"
        )
        accepted = self.run_cmake()
        self.assertEqual(accepted.returncode, 0, accepted.stderr)

    def test_other_target_git_tag_does_not_satisfy_mlx_pin(self):
        (self.source / "CMakeLists.txt").write_text(
            "FetchContent_Declare(other GIT_TAG v0.32.2)\n"
            "FetchContent_Declare(mlx GIT_TAG v0.99.0)\n"
        )
        other_target = self.run_cmake()
        self.assertNotEqual(other_target.returncode, 0, other_target.stderr)
        self.assertIn("MLX_SOURCE_PIN_MISMATCH", other_target.stderr)

    def test_multiline_fetchcontent_declare_satisfies_mlx_pin(self):
        (self.source / "CMakeLists.txt").write_text(
            "FetchContent_Declare(\n"
            "  mlx\n"
            "  GIT_REPOSITORY \"https://github.com/ml-explore/mlx.git\"\n"
            "  GIT_TAG v0.32.2)\n"
        )
        multiline = self.run_cmake()
        self.assertEqual(multiline.returncode, 0, multiline.stderr)

    def test_non_apple_projects_need_no_source_archive(self):
        (self.vendor / "source.tar.gz").unlink()
        result = self.run_cmake(apple=False)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_persistent_source_and_toolchain_use_explicit_current_repository_inputs(self):
        self.assertEqual(self.run_cmake().returncode, 0)
        original = self.root / 'scripts/toolchain/mlx-offline.cmake'
        persistent = self.root / 'persistent'
        persistent.mkdir()
        toolchain = persistent / 'mlx-offline.cmake'
        shutil.copyfile(original, toolchain)
        original.unlink()
        source = persistent / 'mlx-c'
        shutil.move(self.source, source)
        script = self.script.read_text().replace(str(original), str(toolchain)).replace(str(self.source), str(source))
        self.script.write_text(f'set(PW_MLX_VENDOR_ROOT "{self.vendor}")\n'
                               f'set(PW_MLX_SYS_MANIFEST "{self.crate / "Cargo.toml"}")\n' + script)
        result = self.run_cmake()
        self.assertEqual(result.returncode, 0, result.stderr)
        (source / "CMakeLists.txt").write_text(
            "cmake_minimum_required(VERSION 3.16)\nproject(mlx.data LANGUAGES C)\n"
            "include(FetchContent)\n"
            "FetchContent_Declare(mlx GIT_TAG v0.32.2)\n")
        configured = subprocess.run(
            ["cmake", "-S", str(source), "-B", str(self.root / "project-build"),
             f"-DCMAKE_TOOLCHAIN_FILE={toolchain}",
             f"-DPW_MLX_VENDOR_ROOT={self.vendor}",
             f"-DPW_MLX_SYS_MANIFEST={self.crate / 'Cargo.toml'}"],
            env={**os.environ, "CMAKE_TOOLCHAIN_FILE": str(original)},
            text=True, capture_output=True)
        self.assertEqual(configured.returncode, 0, configured.stderr)
        self.pin['mlx_sys_version'] = '0.7.0'
        rejected = self.run_cmake()
        self.assertNotEqual(rejected.returncode, 0)
        self.assertIn('MLX_SOURCE_PIN_MISMATCH', rejected.stderr)

    def test_vendored_sources_match_their_pinned_digests(self):
        pin = json.loads((ROOT / "third_party/mlx/pin.json").read_text())
        for source in pin["sources"]:
            archive = ROOT / "third_party/mlx" / source["archive"]
            self.assertEqual(hashlib.sha256(archive.read_bytes()).hexdigest(), source["sha256"])
