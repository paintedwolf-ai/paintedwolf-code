"""A macOS bundle is built only from an engine whose every native file carries the Developer ID."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[4]
IDENTITY = "Developer ID Application: Fixture"
TARGET = "aarch64-apple-darwin"
# The header `file` needs to recognize an arm64 Mach-O library.
MACH_O = bytes.fromhex("cffaedfe0c000001000000000600000000000000000000008500000000000000")
# Appends the signature to the file, as codesign changes the bytes it signs.
CODESIGN = f"""#!{sys.executable}
import pathlib, sys
args, path = sys.argv[1:], pathlib.Path(sys.argv[-1])
content = path.read_bytes()
if "-s" in args:
    stamp = b"Timestamp=now\\n" if "--timestamp" in args else b""
    path.write_bytes(content + b"\\nSIGNED\\nAuthority=" + args[args.index("-s") + 1].encode() + b"\\n" + stamp)
elif "--verify" in args:
    sys.exit(0 if b"\\nSIGNED\\n" in content else 1)
else:
    sys.stderr.write(content.partition(b"\\nSIGNED\\n")[2].decode())
"""


class BundleSigningTests(unittest.TestCase):
    def test_a_release_without_its_signing_identity_is_refused_before_any_build_tool_runs(self):
        tools = Path(self.enterContext(tempfile.TemporaryDirectory()))
        ran = tools / "ran"
        (tools / "rustc").write_text("#!/bin/sh\necho aarch64-apple-darwin\n")
        for name in ("bun", "go", "cargo"):
            (tools / name).write_text(f"#!/bin/sh\necho {name} >> '{ran}'\nexit 1\n")
        for tool in tools.iterdir():
            tool.chmod(0o755)
        result = subprocess.run(["bash", str(ROOT / "scripts/den-build-bundle.sh")], cwd=ROOT,
                                env={**os.environ, "APPLE_SIGNING_IDENTITY": "", "APPLE_ENGINE_PROVISIONING_PROFILE": "",
                                     "PATH": str(tools) + os.pathsep + os.environ["PATH"]},
                                capture_output=True, text=True)
        self.assertEqual(result.returncode, 2)
        self.assertIn("APPLE_SIGNING_IDENTITY", result.stderr)
        self.assertIn("APPLE_ENGINE_PROVISIONING_PROFILE", result.stderr)
        self.assertFalse(ran.exists())

    def package(self, stray):
        """Run the packaging phase over an engine that also holds one native file no signing step owns."""
        base = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        root, tools = base / "checkout", base / "tools"
        scripts, tauri = root / "scripts", root / "lycaon-den/src-tauri"
        engine = tauri / "engine-root"
        for directory in (scripts / "toolchain", tools, root / "lycaon/internal/platformfloor"):
            directory.mkdir(parents=True)
        for name in ("den-build-bundle.sh", "toolchain/rust-path-remap.sh"):
            shutil.copyfile(ROOT / "scripts" / name, scripts / name)
        shutil.copyfile(ROOT / "lycaon/internal/platformfloor/macos_floor.txt",
                        root / "lycaon/internal/platformfloor/macos_floor.txt")
        (scripts / "sync-den-versions.sh").write_text("")
        (scripts / "stage-macos-host.py").write_text("")
        (scripts / "update_keys.py").write_text("print('{}')\n")
        (scripts / "release-metadata.py").write_text("print('PRODUCT_VERSION=1.2.3')\n")
        library = engine / "portable-python/engine/libpw_cpython_wasi.dylib"
        natives = {library: b"python", engine / "portable-python/lib/extension.so": b"extension",
                   engine / "gitengine/bin/git": b"git", engine / "helpers/stray": stray}
        for path, content in natives.items():
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(MACH_O + content)
        for path in (tauri / "binaries" / f"pw-{TARGET}", tauri / "target" / TARGET / "release/painted-wolf-code"):
            path.parent.mkdir(parents=True)
            path.write_text("compiled")
            path.chmod(0o755)
        archive = base / "compiled.tar"
        with tarfile.open(archive, "w") as compiled:
            compiled.add(tauri, tauri.relative_to(root))
        shutil.rmtree(tauri)
        bundled = base / "bundled"
        stubs = {"uname": "#!/bin/sh\necho Darwin\n", "rustc": f"#!/bin/sh\necho {TARGET}\n",
                 "go": "#!/bin/sh\n", "cargo": "#!/bin/sh\n", "codesign": CODESIGN,
                 "bun": f"#!/bin/sh\necho \"$*\" >> '{bundled}'\n"}
        if sys.platform != "darwin":
            stubs["stat"] = f"#!{sys.executable}\nimport os, sys\nprint(os.path.getsize(sys.argv[-1]))\n"
        for name, body in stubs.items():
            (tools / name).write_text(body)
            (tools / name).chmod(0o755)
        environment = {key: value for key, value in os.environ.items()
                       if not key.startswith(("APPLE_", "TAURI_", "LYCAON_", "GITHUB_"))}
        result = subprocess.run(["bash", str(scripts / "den-build-bundle.sh"), "--phase", "package",
                                 "--archive", str(archive)], capture_output=True, text=True,
                                env={**environment, "PATH": f"{tools}{os.pathsep}{os.environ['PATH']}",
                                     "APPLE_SIGNING_IDENTITY": IDENTITY,
                                     "APPLE_ENGINE_PROVISIONING_PROFILE": "fixture"})
        return result, bundled, engine, library

    def test_the_bundle_holds_signed_native_files_and_names_the_signed_python_engine(self):
        result, bundled, engine, library = self.package(
            f"stray\nSIGNED\nAuthority={IDENTITY}\nTimestamp=now\n".encode())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("tauri bundle", bundled.read_text())
        for path in (library, engine / "portable-python/lib/extension.so", engine / "gitengine/bin/git"):
            self.assertIn(f"Authority={IDENTITY}\nTimestamp=now".encode(), path.read_bytes(), path)
        produced, signed = MACH_O + b"python", library.read_bytes()
        self.assertEqual(json.loads((library.parent / "signed-engine-binding.json").read_text()), {
            "schema_version": 1, "library_name": library.name,
            "producer_sha256": hashlib.sha256(produced).hexdigest(), "producer_size_bytes": len(produced),
            "signed_sha256": hashlib.sha256(signed).hexdigest(), "signed_size_bytes": len(signed)})

    def test_a_native_file_without_a_timestamped_developer_id_signature_stops_the_bundle(self):
        for name, signature in (("unsigned", ""), ("ad hoc", "\nSIGNED\nSignature=adhoc\nTimestamp=now\n"),
                                ("no timestamp", f"\nSIGNED\nAuthority={IDENTITY}\n")):
            with self.subTest(name):
                result, bundled, engine, _ = self.package(b"stray" + signature.encode())
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(str(engine / "helpers/stray"), result.stderr)
                self.assertFalse(bundled.exists())
