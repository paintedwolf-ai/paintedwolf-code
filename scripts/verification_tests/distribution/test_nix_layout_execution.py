"""Final Nix manifest identities describe installed ELFs after all fixups."""

import hashlib
import json
import os
from pathlib import Path
import stat
import struct
import tempfile
import unittest

from linux_release import nix_layout


class NixFinalLayoutTests(unittest.TestCase):
    def fixture(self, directory, architecture="x86_64"):
        output = Path(directory).resolve()
        root = output / "lib/painted-wolf-code"
        (root / "bin").mkdir(mode=0o755, parents=True)
        (root / "engine-root").mkdir(mode=0o755)
        for name, contents in (("release-version", "1.0.2-rc6\n"),
                               ("THIRD-PARTY-NOTICES.md", "Dependency notices\n")):
            path = root / name
            path.write_text(contents)
            path.chmod(0o644)
        for role in nix_layout.ROLES:
            self.elf(root / "bin" / role, architecture)
        return output, root

    def elf(self, path, architecture):
        header = bytearray(64)
        header[:7] = b"\x7fELF\x02\x01\x01"
        struct.pack_into("<H", header, 18, nix_layout.MACHINES[architecture])
        path.write_bytes(header)
        path.chmod(0o755)

    def seal(self, output, architecture="x86_64"):
        return nix_layout.seal(output, architecture, "1.0.2-rc6", Path("/selected-nix/bin/nix-store"))

    def test_sealed_metadata_uses_fixed_modes_without_normalizing_other_payloads(self):
        with tempfile.TemporaryDirectory() as directory:
            output, root = self.fixture(directory)
            previous_umask = os.umask(0o002)
            try:
                manifest = self.seal(output)
                for name in ("nix-layout.json", "manifest.json"):
                    self.assertEqual(stat.S_IMODE((root / name).stat().st_mode), 0o644)
                layout = next(item for item in manifest["payload"] if item["path"] == "nix-layout.json")
                self.assertEqual(layout["mode"], 0o644)
                payload = root / "engine-root" / "group-writable"
                payload.write_text("an unrelated build input")
                with self.assertRaisesRegex(ValueError, "unsafe payload mode: engine-root/group-writable"):
                    self.seal(output)
                self.assertEqual(stat.S_IMODE(payload.stat().st_mode), 0o664)
            finally:
                os.umask(previous_umask)

    def test_generation_ships_a_user_namespace_grant_for_its_exact_engine_only(self):
        with tempfile.TemporaryDirectory() as directory:
            output, root = self.fixture(directory)
            self.seal(output)
            engine = str(root / "bin/pw")
            name = "paintedwolf-engine-" + hashlib.sha256(engine.encode()).hexdigest()
            profiles = list((output / "share/painted-wolf-code/apparmor").iterdir())
            self.assertEqual([path.name for path in profiles], [name])
            self.assertEqual(profiles[0].read_text(), "abi <abi/4.0>,\n\n"
                             f'profile {name} "{engine}" flags=(unconfined) {{\n  userns,\n}}\n')

    def test_both_native_architectures_retain_final_fixup_bytes_and_generation_paths(self):
        for architecture in nix_layout.MACHINES:
            with self.subTest(architecture=architecture), tempfile.TemporaryDirectory() as directory:
                output, root = self.fixture(directory, architecture)
                executable = root / "bin/pw"
                with executable.open("ab") as target:
                    target.write(b"final ELF fixup bytes")
                (root / "pw-link").symlink_to("bin/pw")
                manifest = self.seal(output, architecture)
                self.assertEqual(manifest["format_version"], 2)
                rows = manifest["executables"]
                row = next(row for row in rows if row["path"] == str(executable))
                self.assertEqual(row["sha256"], hashlib.sha256(executable.read_bytes()).hexdigest())
                self.assertEqual(row["size"], executable.stat().st_size)
                payload_row = next(item for item in manifest["payload"] if item["path"] == "bin/pw")
                self.assertEqual(payload_row["sha256"], row["sha256"])
                self.assertEqual(payload_row["size"], row["size"])
                self.assertIsNone(payload_row["target"])
                directory = next(item for item in manifest["payload"] if item["path"] == "bin")
                link = next(item for item in manifest["payload"] if item["path"] == "pw-link")
                for item in (directory, link):
                    self.assertIsNone(item["sha256"])
                    self.assertIsNone(item["size"])
                self.assertIsNone(directory["target"])
                self.assertEqual(link["target"], "bin/pw")
                receipt = json.loads((root / "nix-layout.json").read_text())
                self.assertEqual(receipt, {"format_version": 1, "output": str(output),
                    "nix_store": "/selected-nix/bin/nix-store"})
                self.assertNotIn("trusted", receipt)

    def test_distinct_settings_observer_is_required_and_sealed_after_fixups(self):
        with tempfile.TemporaryDirectory() as directory:
            output, root = self.fixture(directory)
            observer = root / "bin/pw-desktop-settings"
            observer.write_bytes(observer.read_bytes() + b"final observer bytes")
            rows = self.seal(output)["executables"]
            selected = next(row for row in rows if row["path"] == str(observer))
            self.assertEqual(selected["sha256"], hashlib.sha256(observer.read_bytes()).hexdigest())
            observer.unlink()
            with self.assertRaises(ValueError):
                self.seal(output)

    def test_roles_cannot_be_wrappers_symlinks_or_another_architecture(self):
        for mutation in ["script", "symlink", "architecture", "mode"]:
            with self.subTest(mutation=mutation), tempfile.TemporaryDirectory() as directory:
                output, root = self.fixture(directory)
                path = root / "bin/pw"
                if mutation == "script":
                    path.write_bytes(b"#!/bin/sh\nexec /other/engine\n")
                elif mutation == "symlink":
                    path.unlink()
                    path.symlink_to(root / "bin/pw-logs")
                elif mutation == "architecture":
                    self.elf(path, "aarch64")
                else:
                    path.chmod(0o644)
                with self.assertRaises(ValueError):
                    self.seal(output)
                self.assertFalse((root / "manifest.json").exists())

    def test_resource_elves_are_audited_and_privileged_modes_are_refused(self):
        for mutation in ["architecture", "setuid", "version", "notices"]:
            with self.subTest(mutation=mutation), tempfile.TemporaryDirectory() as directory:
                output, root = self.fixture(directory)
                helper = root / "engine-root/helper"
                self.elf(helper, "aarch64" if mutation == "architecture" else "x86_64")
                if mutation == "setuid":
                    helper.chmod(0o4755)
                elif mutation == "version":
                    (root / "release-version").write_text("1.0.1\n")
                elif mutation == "notices":
                    (root / "THIRD-PARTY-NOTICES.md").write_text("")
                with self.assertRaises(ValueError):
                    self.seal(output)

    def test_only_real_generation_path_and_explicit_registrar_are_accepted(self):
        with tempfile.TemporaryDirectory() as directory:
            output, _ = self.fixture(directory)
            alias = output / "profile"
            alias.symlink_to(output, target_is_directory=True)
            for path, tool in [(alias, Path("/nix/bin/nix-store")), (output, Path("nix-store"))]:
                with self.subTest(path=path), self.assertRaises(ValueError):
                    nix_layout.seal(path, "x86_64", "1.0.2-rc6", tool)
