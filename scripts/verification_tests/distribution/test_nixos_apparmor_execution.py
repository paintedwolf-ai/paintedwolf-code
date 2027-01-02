"""Nix and NixOS generations ship user-namespace grants for exactly their own executables."""
import contextlib
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

from linux_release import nix_apparmor
from scripts.linux_release import nix_apparmor

SOURCE = Path(__file__).resolve().parents[3] / "packaging/nix/apparmor.py"
SPEC = importlib.util.spec_from_file_location("selected_apparmor", SOURCE)
APPARMOR = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(APPARMOR)


class SelectedEngineAppArmorTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.package = Path(self.temp.name).resolve() / "generation"
        self.root = self.package / "lib/painted-wolf-code"
        self.engine = self.root / "bin/pw"
        self.engine.parent.mkdir(parents=True)
        data = b"\x7fELF\x02\x01\x01" + b"\0" * 11 + b"\x3e\0"
        self.engine.write_bytes(data)
        self.engine.chmod(0o755)
        digest = hashlib.sha256(data).hexdigest()
        self.manifest = {"format_version": 2, "package": "painted-wolf-code",
                         "version": "1.0.2",
                         "architecture": "x86_64", "install_root": str(self.root),
                         "executables": [{"path": str(self.engine), "size": len(data),
                                          "sha256": digest}],
                         "payload": [{"path": "bin", "kind": "directory", "mode": 0o755},
                                     {"path": "bin/pw", "kind": "file", "mode": 0o755,
                                      "size": len(data), "sha256": digest}]}
        self.save()

    def save(self):
        (self.root / "manifest.json").write_text(json.dumps(self.manifest))

    def test_requires_sealed_format_2_and_refuses_other_versions(self):
        v1 = {k: v for k, v in self.manifest.items() if k != "payload"}
        v1["format_version"] = 1
        (self.root / "manifest.json").write_text(json.dumps(v1))
        with self.assertRaisesRegex(ValueError, "manifest does not identify"):
            APPARMOR.profile(self.package)

        for bad_version in (0, 1, 3, 99, True, "2"):
            with self.subTest(format_version=bad_version):
                self.manifest["format_version"] = bad_version
                self.save()
                with self.assertRaisesRegex(ValueError, "manifest does not identify"):
                    APPARMOR.profile(self.package)
        self.manifest["format_version"] = 2
        self.manifest["payload"] = []
        self.save()
        with self.assertRaisesRegex(ValueError, "manifest does not identify"):
            APPARMOR.profile(self.package)
        del self.manifest["payload"]
        self.save()
        with self.assertRaisesRegex(ValueError, "manifest does not identify"):
            APPARMOR.profile(self.package)

    def test_only_exact_engine_receives_userns(self):
        result = APPARMOR.profile(self.package)
        self.assertIn('"' + str(self.engine) + '" flags=(unconfined)', result)
        self.assertEqual(result.count("userns,"), 1)
        self.assertNotIn("**", result)
        self.assertNotIn("pw-vault-identity", result)

    def test_changed_bytes_refused(self):
        self.engine.write_bytes(self.engine.read_bytes() + b"changed")
        with self.assertRaisesRegex(ValueError, "bytes differ"):
            APPARMOR.profile(self.package)

    def test_symlink_refused(self):
        target = self.engine.with_name("other")
        self.engine.rename(target)
        self.engine.symlink_to(target)
        with self.assertRaisesRegex(ValueError, "physical"):
            APPARMOR.profile(self.package)

    def test_duplicate_manifest_identity_refused(self):
        self.manifest["executables"] *= 2
        self.save()
        with self.assertRaisesRegex(ValueError, "bytes differ"):
            APPARMOR.profile(self.package)

    def test_foreign_architecture_refused(self):
        self.manifest["architecture"] = "aarch64"
        self.save()
        with self.assertRaisesRegex(ValueError, "native ELF"):
            APPARMOR.profile(self.package)

    def test_manifest_directory_refused(self):
        manifest = self.root / "manifest.json"
        manifest.unlink()
        manifest.mkdir()
        with self.assertRaisesRegex(ValueError, "regular file"):
            APPARMOR.profile(self.package)

    def test_literal_path_metacharacters_and_controls(self):
        self.assertEqual(APPARMOR.literal('/nix/store/x*[a]?{b}^"\\/pw'),
                         '"/nix/store/x\\*\\[a\\]\\?\\{b\\}\\^\\"\\\\/pw"')
        for value in ("", "/x\ny", "/x\0y"):
            with self.assertRaises(ValueError):
                APPARMOR.literal(value)

    def test_both_consumers_use_the_same_literal_contract(self):
        path = '/nix/store/a"b\\c*d?e[f]g{h}i^j/bin/pw'
        expected = '"/nix/store/a\\"b\\\\c\\*d\\?e\\[f\\]g\\{h\\}i\\^j/bin/pw"'
        for encoder in (APPARMOR.literal, nix_apparmor.literal):
            self.assertEqual(encoder(path), expected)
            for character in [*(chr(value) for value in range(32)), chr(127)]:
                with self.subTest(character=ord(character)), self.assertRaises(ValueError):
                    encoder('/nix/store/a' + character + '/bin/pw')

    def test_standalone_renderer_needs_only_the_staged_shared_grammar(self):
        with tempfile.TemporaryDirectory() as directory:
            staged = Path(directory)
            grammar = staged / 'modules/linux_release'
            grammar.mkdir(parents=True)
            shutil.copyfile(SOURCE.parents[1].parent / 'scripts/linux_release/apparmor_attachment.py',
                            grammar / 'apparmor_attachment.py')
            renderer = staged / 'renderer.py'
            shutil.copyfile(SOURCE, renderer)
            result = subprocess.run([sys.executable, str(renderer), str(self.package)], cwd=staged,
                env={'PATH': os.defpath, 'PYTHONPATH': str(grammar.parent)},
                capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout, 'abi <abi/4.0>,\n' + APPARMOR.profile(self.package) + '\n')


class NixAppArmorGrantTests(unittest.TestCase):
    def test_each_role_grants_only_its_literal_executable(self):
        executable = Path("/nix/store/" + "0" * 32 + "-tools/bin/opengrep-artifact")
        name, text = nix_apparmor.profile("scanner-builder", executable)
        self.assertEqual(name, "paintedwolf-scanner-builder-" + hashlib.sha256(str(executable).encode()).hexdigest())
        self.assertEqual(text, f'abi <abi/4.0>,\n\nprofile {name} "{executable}" flags=(unconfined) {{\n  userns,\n}}\n')
        self.assertTrue(nix_apparmor.profile("engine", executable)[0].startswith("paintedwolf-engine-"))
        self.assertEqual(nix_apparmor.literal('/nix/store/x-a"b*c[d]{e}^'), '"/nix/store/x-a\\"b\\*c\\[d\\]\\{e\\}\\^"')
        for role, path in (("browser", executable), ("engine", Path("bin/pw"))):
            with self.subTest(role=role), self.assertRaises(ValueError):
                nix_apparmor.profile(role, path)
        with self.assertRaises(ValueError):
            nix_apparmor.literal("/nix/store/x-engine\n")

    def test_command_writes_the_grant_inside_the_output_that_owns_the_executable(self):
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory).resolve()
            executable = output / "bin/opengrep-artifact"
            executable.parent.mkdir()
            executable.write_text("")
            printed = io.StringIO()
            with contextlib.redirect_stdout(printed):
                self.assertEqual(nix_apparmor.main(["scanner-builder", str(executable), str(output)]), 0)
            written = Path(printed.getvalue().strip())
            self.assertEqual(written.parent, output / "share/painted-wolf-code/apparmor")
            self.assertIn(f'"{executable}"', written.read_text())
            other = Path(tempfile.mkdtemp(dir=directory))
            with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as refused:
                nix_apparmor.main(["engine", str(executable), str(other)])
            self.assertEqual(refused.exception.code, 1)
            self.assertFalse((other / "share").exists())

    def test_verification_setup_loads_exact_scanner_builder_grant_after_nix_provisioning(self):
        import yaml

        action_path = SOURCE.parents[2] / ".github/actions/setup-verification/action.yml"
        action = yaml.safe_load(action_path.read_text(encoding="utf-8"))
        steps = action["runs"]["steps"]
        nix_prepare = next(
            i for i, step in enumerate(steps)
            if step.get("name") == "Provision pinned Nix and locked inputs"
        )
        grant_step = next(
            (i, step) for i, step in enumerate(steps)
            if step.get("name") == "Grant the Nix scanner builder user namespaces"
        )
        self.assertGreater(grant_step[0], nix_prepare)
        condition = grant_step[1].get("if", "")
        self.assertIn("inputs.nix == 'true'", condition)
        self.assertIn("runner.os == 'Linux'", condition)
        self.assertIn("inputs.lookup-only != 'true'", condition)
        script = grant_step[1].get("run", "")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            bin_dir = root / "bin"
            bin_dir.mkdir()
            etc_apparmor = root / "etc/apparmor.d"
            etc_apparmor.mkdir(parents=True)
            log = root / "sudo.jsonl"
            out_dir = root / "nix-out"
            grant_file = out_dir / "share/painted-wolf-code/apparmor/paintedwolf-scanner-builder-abc123"
            grant_file.parent.mkdir(parents=True)
            grant_file.write_text('abi <abi/4.0>,\n\nprofile paintedwolf-scanner-builder-abc123 "/nix/store/x/bin/opengrep" flags=(unconfined) {\n  userns,\n}\n')
            unrelated_file = out_dir / "share/painted-wolf-code/apparmor/unrelated-profile"
            unrelated_file.write_text("unrelated\n")

            fake_cat = bin_dir / "cat"
            fake_cat.write_text(f"""#!{sys.executable}
import os, sys
if len(sys.argv) == 2 and sys.argv[1] == "/proc/sys/kernel/apparmor_restrict_unprivileged_userns":
    print(os.environ.get("FAKE_RESTRICT_USERNS", "1"))
else:
    for path in sys.argv[1:]:
        sys.stdout.write(open(path).read())
""")
            fake_cat.chmod(0o755)
            fake_python = bin_dir / "python3"
            fake_python.write_text(f"""#!{sys.executable}
import os, sys
assert os.environ["PATH"].split(os.pathsep)[0] == os.environ["FAKE_BIN_DIR"], os.environ["PATH"]
assert len(sys.argv) >= 3 and sys.argv[1] == "-c" and "nix_closure_notices" in sys.argv[2] and "derivation" in sys.argv[2], sys.argv
print("/nix/store/00000000000000000000000000000000-scanner-builder.drv")
""")
            fake_python.chmod(0o755)
            fake_nix = bin_dir / "nix"
            fake_nix.write_text(f"""#!{sys.executable}
import os, sys
assert os.environ["PATH"].split(os.pathsep)[0] == os.environ["FAKE_BIN_DIR"], os.environ["PATH"]
assert sys.argv[1] == "build"
assert "/nix/store/00000000000000000000000000000000-scanner-builder.drv^out" in sys.argv, sys.argv
print(os.environ["FAKE_NIX_OUT"])
""")
            fake_nix.chmod(0o755)
            fake_sudo = bin_dir / "sudo"
            fake_sudo.write_text(f"""#!{sys.executable}
import json, os, pathlib, shutil, sys
args = sys.argv[1:]
etc = pathlib.Path(os.environ["FAKE_ETC_APPARMOR"])
with open(os.environ["SUDO_LOG"], "a") as stream:
    stream.write(json.dumps(args) + "\\n")
if args[0] == "install":
    src, dst = pathlib.Path(args[-2]), pathlib.Path(args[-1])
    assert dst.parent == pathlib.Path("/etc/apparmor.d")
    shutil.copyfile(src, etc / dst.name)
elif args[0] == "apparmor_parser":
    assert args[1] == "-r"
    loaded = etc / pathlib.Path(args[2]).name
    assert loaded.is_file()
else:
    raise SystemExit("unexpected sudo command: " + " ".join(args))
""")
            fake_sudo.chmod(0o755)
            env = {
                **os.environ,
                "PATH": str(bin_dir) + os.pathsep + os.environ["PATH"],
                "FAKE_BIN_DIR": str(bin_dir),
                "FAKE_NIX_OUT": str(out_dir),
                "FAKE_ETC_APPARMOR": str(etc_apparmor),
                "SUDO_LOG": str(log),
            }
            subprocess.run(["bash", "-c", script], env=env, cwd=root, check=True, capture_output=True)
            calls = [json.loads(line) for line in log.read_text().splitlines()]
            self.assertEqual([c[0] for c in calls], ["install", "apparmor_parser"])
            self.assertEqual(calls[1], ["apparmor_parser", "-r", "/etc/apparmor.d/paintedwolf-scanner-builder-abc123"])
            self.assertEqual((etc_apparmor / "paintedwolf-scanner-builder-abc123").read_text(), grant_file.read_text())
            self.assertFalse((etc_apparmor / "unrelated-profile").exists())

            log.unlink()
            disabled = subprocess.run(["bash", "-c", script], env={**env, "FAKE_RESTRICT_USERNS": "0"},
                                      cwd=root, capture_output=True)
            self.assertEqual(disabled.returncode, 0, disabled.stderr)
            self.assertFalse(log.exists())

            empty_out = root / "empty-out"
            empty_out.mkdir()
            failed = subprocess.run(["bash", "-c", script], env={**env, "FAKE_NIX_OUT": str(empty_out)},
                                    cwd=root, capture_output=True)
            self.assertNotEqual(failed.returncode, 0)
            self.assertFalse(log.exists())
