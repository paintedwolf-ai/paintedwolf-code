"""Build a reproducible small image from real archive and WASM inputs."""

import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import runpy
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch
import zipfile


BUILDER = Path(__file__).with_name("build-image.py")
WASM_HEADER = b"\x00asm\x01\0\0\0"


def tar_fixture(path, members):
    mode = "w:bz2" if path.suffix == ".bz2" else "w:gz"
    with tarfile.open(path, mode) as archive:
        for name, data in members.items():
            entry = tarfile.TarInfo(name)
            if data is None:
                entry.type = tarfile.DIRTYPE
                archive.addfile(entry)
            else:
                entry.size = len(data)
                archive.addfile(entry, io.BytesIO(data))
    return path


def wheel_fixture(path, members):
    with zipfile.ZipFile(path, "w") as wheel:
        for name, data in members.items():
            wheel.writestr(name, data)
    return path


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def source_spec(path):
    return {"filename": path.name, "source_url": path.as_uri(), "source_sha256": sha(path)}


def package_spec(name, kind, **source):
    return {
        "name": name, "normalized_name": name.lower(), "version": "1.0",
        "source_kind": kind, "public": True, "imports": [], "backend": "pure-python",
        "features": {}, "console_scripts": {}, "has_package_data": False, "license": "MIT",
        **source,
    }


def load_builder():
    return runpy.run_path(str(BUILDER))


def standalone_builder(root):
    pack = BUILDER.with_name("build-lgpl-compliance-pack.py")
    lock = root / "kit-lock.json"
    lock.write_text("{}")
    with patch.object(sys, "argv", [str(pack), "--lock", str(lock), "--cache-dir", str(root / "cache"),
                                     "--out-dir", str(root / "kit")]):
        runpy.run_path(str(pack), run_name="__main__")
    return root / "kit/build-scripts"


def isolated_kit_env():
    repo_root = BUILDER.resolve().parents[2]
    env = {k: v for k, v in os.environ.items() if k != "PYTHONPATH"}
    third_party = []
    for entry in os.environ.get("PYTHONPATH", "").split(os.pathsep):
        if not entry:
            continue
        resolved = Path(entry).resolve()
        if resolved == repo_root or repo_root in resolved.parents or (resolved / "ci_policy").exists():
            continue
        third_party.append(entry)
    if third_party:
        env["PYTHONPATH"] = os.pathsep.join(third_party)
    env["SOURCE_DATE_EPOCH"] = "1"
    return env


def archive_imports():
    def uleb(n):
        data = bytearray()
        while n > 127:
            data.append((n & 127) | 128)
            n >>= 7
        data.append(n)
        return bytes(data)

    def name(s):
        value = s.encode()
        return uleb(len(value)) + value

    entries = []
    for mod, exported, kind, spec in [
        ("wasi_snapshot_preview1", "fd_write", 0, b"\0"),
        ("wasi_snapshot_preview1", "path_open", 0, b"\0"),
        ("wasi_snapshot_preview1", "sock_accept", 0, b"\0"),
        ("wasi_snapshot_preview1", "proc_raise", 0, b"\0"),
        ("wasi_snapshot_preview1", "unknown", 0, b"\0"),
        ("external", "fd_write", 0, b"\0"),
        ("wasi_snapshot_preview1", "fd_write", 1, b"\x70\x01\x01\x02"),
        ("external", "memory", 2, b"\x01\x01\x02"),
        ("external", "global", 3, b"\x7f\0"),
    ]:
        entries.append(name(mod) + name(exported) + bytes([kind]) + spec)
    body = uleb(len(entries)) + b"".join(entries)
    return WASM_HEADER + b"\0\x01\0" + b"\x02" + uleb(len(body)) + body


class BuildImageTests(unittest.TestCase):
    def test_builder_produces_reproducible_manifest_and_artifact(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            interpreter = tar_fixture(root / "interpreter.tar.gz", {
                "bin/": None, "bin/python.wasm": archive_imports(),
                "usr/local/lib/python3.12/os.py": b"NAME = 'fixture'\n",
                "usr/local/lib/python3.12/._os.py": b"\x00\x05\x16\x07Mac OS X",
                "lib/python3.12/__pycache__/skip.pyc": b"skip",
            })
            wheel = wheel_fixture(root / "icalendar.whl", {
                "icalendar/": "", "icalendar/__init__.py": "from icalendar.cal import Calendar\n",
                "icalendar-1.0.dist-info/METADATA": "Name: icalendar\nVersion: 1.0\n",
                "icalendar-1.0.dist-info/RECORD": "icalendar/__init__.py,fixture,0\n",
                "icalendar-1.0.data/bin/skip-me": "skip",
            })
            reportlab_wheel = wheel_fixture(root / "reportlab.whl", {
                "reportlab/__init__.py": "VERSION = '5.1.3'\n",
                "reportlab/fonts/00readme.txt": "fonts readme\n",
                "reportlab/fonts/bitstream-vera-license.txt": "Vera license\n",
                "reportlab/fonts/DarkGarden-copying.txt": "DarkGarden copying\n",
                "reportlab/fonts/DarkGarden-copying-gpl.txt": "DarkGarden gpl\n",
                "reportlab/fonts/DarkGarden-readme.txt": "DarkGarden readme\n",
                "reportlab/fonts/DarkGarden-changelog.txt": "DarkGarden changelog\n",
                "reportlab/fonts/DarkGarden.sfd": "SplineFontDB: 1.0\n",
                "reportlab-5.1.3.dist-info/licenses/LICENSE": "ReportLab BSD license\n",
                "reportlab-5.1.3.dist-info/METADATA": "Name: reportlab\nVersion: 5.1.3\n",
                "reportlab-5.1.3.dist-info/RECORD": "reportlab/__init__.py,fixture,0\n",
            })
            numpy = tar_fixture(root / "numpy.tar.gz", {
                "numpy-1.0/": None,
                "numpy-1.0/PKG-INFO": b"Name: numpy\nVersion: 1.0\n",
                "numpy-1.0/LICENSE.txt": b"Fixture license\n",
                "numpy-1.0/numpy/__init__.py": b"VERSION = 'fixture'\n",
                "numpy-1.0/numpy/tests/test_skip.py": b"skip",
                "numpy-1.0/numpy/meson.build": b"skip",
                "numpy-1.0/numpy/native.so": b"skip",
            })
            pandas = tar_fixture(root / "pandas.tar.gz", {
                "pandas-1.0/PKG-INFO": b"Name: pandas\nVersion: 1.0\n",
                "pandas-1.0/_version_meson.py": b"VERSION = 'fixture'\n",
                "pandas-1.0/pandas/__init__.py": b"VERSION = 'fixture'\n",
                "pandas-1.0/pandas/core/interchange/from_dataframe.py": b"\nimport ctypes\n",
                "pandas-1.0/pandas/io/common.py": b"\nimport mmap\n",
            })
            fonts = tar_fixture(root / "fonts.tar.bz2", {
                "font/": None, "font/Fixture.ttf": b"font bytes",
                "font/LICENSE": b"fixture font license",
            })
            builtin_extensions = {
                "zlib": "1.0", "bzip2": "1.0", "sqlite3": "1.0", "libjpeg": "1.0",
                "libxml2": "1.0", "libxslt": "1.0", "pillow": "1.0", "lxml": "1.0",
                "regex": "1.0", "numpy": "1.0", "pandas": "1.0",
            }
            lock = {
                "interpreter": {
                    **source_spec(interpreter), "name": "cpython", "version": "3.12.0",
                    "target": "wasm32-wasi", "release_tag": "fixture", "wasi_sdk": "fixture",
                    "builtin_extensions": builtin_extensions,
                },
                "distributions": [
                    package_spec("icalendar", "wheel", **source_spec(wheel)),
                    {**package_spec("reportlab", "wheel", **source_spec(reportlab_wheel)), "version": "5.1.3"},
                    package_spec("numpy", "sdist_pure_python", **source_spec(numpy)),
                    package_spec("pandas", "sdist_pure_python", **source_spec(pandas)),
                    package_spec("rpds-py", "wasi_pure_python", source_url="urn:fixture:rpds"),
                ],
                "bundled_fonts": [{
                    **source_spec(fonts), "license": "Fixture-OFL", "license_member": "font/LICENSE",
                    "license_dest": "Fixture-LICENSE.txt",
                    "files": [{"archive_member": "font/Fixture.ttf", "dest_name": "Fixture.ttf",
                               "family": "Fixture", "style": "Regular"}],
                }],
            }
            lock_path = root / "lock.json"
            lock_path.write_text(json.dumps(lock))
            out = root / "out"
            cache = root / "cache"
            command = [
                str(BUILDER), "--lock", str(lock_path), "--cache-dir", str(cache),
                "--out-dir", str(out), "--metered-wasm-sha256", "a" * 64,
            ]
            standalone_cache = root / "standalone-cache"
            standalone_out = root / "standalone-out"
            standalone_command = [
                "--lock", str(lock_path), "--cache-dir", str(standalone_cache),
                "--out-dir", str(standalone_out), "--metered-wasm-sha256", "a" * 64,
            ]
            with (patch.object(sys, "argv", command), patch.dict("os.environ", {"SOURCE_DATE_EPOCH": "1"}),
                  contextlib.redirect_stdout(io.StringIO())):
                runpy.run_path(str(BUILDER), run_name="__main__")
                initial_tar = (out / "portable-python-image.tar.gz").read_bytes()
                kit = standalone_builder(root)
                # Relocate into a checkout-shaped parent containing matching dependencies
                # to prove a packaged kit never borrows parent imports or policy files.
                checkout_like = root / "checkout-like"
                parent_scripts = checkout_like / "scripts"
                parent_scripts.mkdir(parents=True)
                shutil.copytree(kit / "ci_policy", parent_scripts / "ci_policy")
                shutil.copytree(kit / "license_policy", parent_scripts / "license_policy")
                parent_policy = checkout_like / "lycaon/internal/pythonruntime"
                parent_policy.mkdir(parents=True)
                shutil.copy2(kit / "wasi-imports.json", parent_policy / "wasi-imports.json")
                relocated = parent_scripts / "relocated-standalone-builder"
                shutil.copytree(kit, relocated)
                no_pythonpath_env = {k: v for k, v in os.environ.items() if k != "PYTHONPATH"}
                resolved_origins = subprocess.check_output(
                    [
                        sys.executable,
                        "-B",
                        "-c",
                        "import runpy, sys; runpy.run_path(sys.argv[1]); "
                        "print(sys.modules['ci_policy.download'].__file__); "
                        "print(sys.modules['license_policy'].__file__)",
                        str(relocated / BUILDER.name),
                    ],
                    cwd=checkout_like,
                    env=no_pythonpath_env,
                    text=True,
                ).strip().splitlines()
                self.assertEqual(Path(resolved_origins[0]).resolve(), (relocated / "ci_policy/download.py").resolve())
                self.assertEqual(Path(resolved_origins[1]).resolve(), (relocated / "license_policy/__init__.py").resolve())
                subprocess.run(
                    [sys.executable, "-B", str(relocated / BUILDER.name), *standalone_command],
                    cwd=checkout_like,
                    env=isolated_kit_env(),
                    check=True,
                    stdout=subprocess.DEVNULL,
                )
                # Incomplete packaged kits must fail closed instead of borrowing parent copies,
                # both with PYTHONPATH cleared and with parent_scripts explicitly on PYTHONPATH.
                parent_pythonpath_env = {**no_pythonpath_env, "PYTHONPATH": str(parent_scripts)}
                for missing in ("license_policy", "ci_policy", "wasi-imports.json"):
                    incomplete = parent_scripts / f"incomplete-{missing.replace('.', '-')}"
                    shutil.copytree(kit, incomplete)
                    target = incomplete / missing
                    if target.is_dir():
                        shutil.rmtree(target)
                    else:
                        target.unlink()
                    for env_name, env in (
                        ("no_pythonpath", no_pythonpath_env),
                        ("parent_pythonpath", parent_pythonpath_env),
                    ):
                        with self.subTest(missing_packaged_dependency=missing, env=env_name):
                            result = subprocess.run(
                                [sys.executable, "-B", str(incomplete / BUILDER.name), "--help"],
                                cwd=checkout_like,
                                env=env,
                                capture_output=True,
                                text=True,
                            )
                            self.assertNotEqual(
                                result.returncode,
                                0,
                                f"incomplete kit missing {missing} ({env_name}) unexpectedly succeeded",
                            )
            self.assertEqual(int.from_bytes(initial_tar[4:8], "little"), 0)
            self.assertFalse(initial_tar[3] & 0x08)
            self.assertEqual(initial_tar, (standalone_out / "portable-python-image.tar.gz").read_bytes())
            image = out / "image"
            manifest = json.loads((image / "image-manifest.json").read_text())
            self.assertEqual(manifest["built_at"], "1970-01-01T00:00:01Z")
            self.assertEqual(manifest["interpreter"]["metered_wasm_sha256"], "a" * 64)
            self.assertEqual([entry["disposition"] for entry in manifest["wasm_imports"]],
                             ["allowed", "mediated", "mediated"] + ["denied"] * 6)
            self.assertEqual([entry["authority"] for entry in manifest["wasm_imports"]],
                             ["runtime", "workspace_adapter"] + ["none"] * 7)
            self.assertEqual([entry["kind"] for entry in manifest["wasm_imports"][-3:]], ["table", "memory", "global"])
            self.assertEqual({d["name"] for d in manifest["distributions"]}, {"icalendar", "reportlab", "numpy", "pandas", "rpds-py"})
            self.assertTrue((image / "packages/numpy/__config__.py").is_file())
            self.assertTrue((image / "packages/pandas/_version_meson.py").is_file())
            self.assertFalse((image / "packages/numpy/tests").exists())
            self.assertFalse((image / "packages/numpy/native.so").exists())
            self.assertFalse((image / "packages/icalendar-1.0.data").exists())
            self.assertFalse((image / "lib/python3.12/__pycache__").exists())
            self.assertFalse((image / "lib/python3.12/._os.py").exists())
            self.assertTrue((image / "packages/reportlab-5.1.3.dist-info/licenses/LICENSE").is_file())
            self.assertTrue((image / "packages/reportlab/fonts/bitstream-vera-license.txt").is_file())
            self.assertTrue((image / "packages/reportlab/fonts/DarkGarden.sfd").is_file())
            self.assertEqual(manifest["bundled_fonts"][0]["sha256"], sha(image / "packages/fonts/Fixture.ttf"))
            notices = (image / "THIRD_PARTY_NOTICES.txt").read_text()
            self.assertIn("Fixture Regular", notices)
            self.assertIn(f"Pillow {builtin_extensions['pillow']}", notices)
            self.assertIn("WASI-SDK fixture", notices)
            self.assertIn("DarkGarden.sfd", notices)
            self.assertIn("bitstream-vera-license.txt", notices)
            self.assertIn("dateutil.tz", (image / "packages/icalendar/__init__.py").read_text())
            self.assertIn("sha256=", (image / "packages/icalendar-1.0.dist-info/RECORD").read_text())
            self.assertIn(sha(out / "portable-python-image.tar.gz"), (out / "SHA256SUMS").read_text())

    def test_standalone_builder_rejects_broken_import_policy(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            kit = standalone_builder(root)
            load_wasi_imports = load_builder()["load_wasi_imports"]
            policy = kit / "wasi-imports.json"
            rows = json.loads(policy.read_text())
            no_pythonpath_env = {k: v for k, v in os.environ.items() if k != "PYTHONPATH"}
            policy.unlink()
            with self.assertRaises(FileNotFoundError):
                load_wasi_imports(policy)
            missing_run = subprocess.run(
                [sys.executable, "-B", str(kit / BUILDER.name), "--help"],
                cwd=root,
                env=no_pythonpath_env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(missing_run.returncode, 0)
            self.assertIn("FileNotFoundError", missing_run.stderr)
            for i, group in enumerate(rows):
                for replacement in ([], [group, group], [group[:1]], [[None]],
                                    [group + [group[1]]], [group + [rows[i - 1][1]]],
                                    [group + ["bad name"]], [["unknown", *group[1:]]]):
                    with self.subTest(group=group[0], replacement=replacement):
                        policy.write_text(json.dumps(rows[:i] + replacement + rows[i + 1:]))
                        with self.assertRaises(ValueError):
                            load_wasi_imports(policy)
            policy.write_text(json.dumps(rows[1:]))
            invalid_run = subprocess.run(
                [sys.executable, "-B", str(kit / BUILDER.name), "--help"],
                cwd=root,
                env=no_pythonpath_env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(invalid_run.returncode, 0)
            self.assertIn("ValueError", invalid_run.stderr)

    def test_builder_rejects_unverified_or_unsuitable_inputs(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            builder = load_builder()
            original = root / "input"
            original.write_bytes(b"contents")
            dest = root / "cached"
            dest.write_bytes(b"stale")
            self.assertEqual(builder["download_verified"](original.as_uri(), dest, sha(original)), dest)
            self.assertEqual(dest.read_bytes(), b"contents")
            with self.assertRaisesRegex(RuntimeError, "SHA-256 mismatch"):
                builder["download_verified"](original.as_uri(), dest, "a" * 64)
            self.assertFalse(dest.exists())
            with self.assertRaisesRegex(ValueError, "valid WebAssembly"):
                builder["parse_wasm_imports"](original)
            wheel = wheel_fixture(root / "invalid.whl", {"alone.py": "pass"})
            with self.assertRaisesRegex(RuntimeError, r"missing .dist-info"):
                builder["install_wheel"](wheel, root / "packages")
            sdist = tar_fixture(root / "invalid.tar.gz", {"numpy-1.0/numpy/__init__.py": b"pass\n"})
            with self.assertRaisesRegex(RuntimeError, "missing PKG-INFO"):
                builder["install_sdist_pure_python"](sdist, {"name": "numpy", "version": "1.0"}, root / "packages")
            (root / "packages/native.so").write_bytes(b"native")
            with self.assertRaisesRegex(RuntimeError, "Forbidden native/source files"):
                builder["assert_no_host_binaries"](root / "packages")

    def test_builder_reads_installed_metadata_and_rejects_lock_mismatch(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            interpreter = tar_fixture(root / "interpreter.tar.gz", {
                "bin/": None, "bin/python.wasm": archive_imports(),
                "usr/local/lib/python3.12/os.py": b"NAME = 'fixture'\n",
            })
            mismatch_wheel = wheel_fixture(root / "reportlab.whl", {
                "reportlab/__init__.py": "VERSION = '5.1.3'\n",
                "reportlab-5.1.3.dist-info/METADATA": "Name: reportlab\nVersion: 5.1.3\n",
                "reportlab-5.1.3.dist-info/RECORD": "reportlab/__init__.py,fixture,0\n",
            })
            builtin_extensions = {
                "zlib": "1.0", "bzip2": "1.0", "sqlite3": "1.0", "libjpeg": "1.0",
                "libxml2": "1.0", "libxslt": "1.0", "pillow": "1.0", "lxml": "1.0",
                "regex": "1.0", "numpy": "1.0", "pandas": "1.0",
            }
            for case, locked_name, locked_version in (
                ("version_mismatch", "reportlab", "1.0"),
                ("name_mismatch", "otherpkg", "5.1.3"),
            ):
                with self.subTest(case=case):
                    lock = {
                        "interpreter": {
                            **source_spec(interpreter), "name": "cpython", "version": "3.12.0",
                            "target": "wasm32-wasi", "release_tag": "fixture", "wasi_sdk": "fixture",
                            "builtin_extensions": builtin_extensions,
                        },
                        "distributions": [
                            {**package_spec(locked_name, "wheel", **source_spec(mismatch_wheel)), "version": locked_version},
                        ],
                        "bundled_fonts": [],
                    }
                    lock_path = root / f"lock-{case}.json"
                    lock_path.write_text(json.dumps(lock))
                    command = [
                        str(BUILDER), "--lock", str(lock_path), "--cache-dir", str(root / f"cache-{case}"),
                        "--out-dir", str(root / f"out-{case}"), "--metered-wasm-sha256", "a" * 64,
                    ]
                    with (patch.object(sys, "argv", command), contextlib.redirect_stdout(io.StringIO())):
                        with self.assertRaisesRegex(RuntimeError, "metadata mismatch"):
                            runpy.run_path(str(BUILDER), run_name="__main__")
