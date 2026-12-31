"""Pacman recipes preserve sealed payload bytes and required installation modes."""

import hashlib
import json
from pathlib import Path
import subprocess
import shutil
import tarfile
import tempfile
import unittest
from unittest.mock import patch

from linux_release.arch import build, recipe, validate_resources, write_payload
from release_semver import pacman_package_version, parse

ROOT = Path(__file__).resolve().parents[3]


class ArchPackageTests(unittest.TestCase):
    def test_build_binds_the_native_package_and_sealed_payload_to_its_receipt(self):
        for container in (False, True):
            with self.subTest(container=container), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                (root / "VERSION").write_text("1.2.3\n")
                (root / "RELEASE_BUILD").write_text("2\n")
                tree = root / "tree"
                tree.mkdir()
                output = root / "out"

                def checked_output(arguments, **_options):
                    if arguments[:2] == ["git", "show"]:
                        return "1234\n"
                    if arguments[:2] == ["git", "rev-parse"]:
                        return "a" * 40 + "\n"
                    self.assertEqual(arguments, ["makepkg", "--printsrcinfo"])
                    return "pkgbase = painted-wolf-code\n"

                def run(arguments, **_options):
                    if arguments[0] == "makepkg":
                        work = next(output.glob("painted-wolf-code-x86_64-recipe-*"))
                        (work / "painted-wolf-code-1.2.3-2-x86_64.pkg.tar.zst").write_bytes(b"native package")
                    return subprocess.CompletedProcess(arguments, 0)

                def write_fixture_payload(_tree, path, _epoch):
                    path.write_bytes(b"sealed fixture")

                def build_fixture_substrate(*_arguments):
                    run(["makepkg"])
                    return {"distribution": "pinned fixture"}

                with patch("linux_release.arch.platform.system", return_value="Linux"), \
                        patch("linux_release.arch.platform.machine", return_value="x86_64"), \
                        patch("linux_release.arch.os.geteuid", return_value=1000), \
                        patch("linux_release.arch.shutil.which", return_value="/usr/bin/makepkg"), \
                        patch("linux_release.arch.validate_resources") as validate, \
                        patch("linux_release.arch.write_payload", side_effect=write_fixture_payload) as payload, \
                        patch("linux_release.arch.recipe", return_value="pkgname=painted-wolf-code\n"), \
                        patch("linux_release.arch.subprocess.check_output", side_effect=checked_output), \
                        patch("linux_release.arch.subprocess.run", side_effect=run) as run_mock, \
                        patch("linux_release.arch.build_in_substrate", side_effect=build_fixture_substrate) as substrate_mock:
                    candidate = build(root, tree, "x86_64", output, container=container)
                validate.assert_called_once()
                self.assertTrue(any("verify-tree" in c.args[0] for c in run_mock.call_args_list), run_mock.call_args_list)
                if container:
                    substrate_mock.assert_called_once()
                    self.assertFalse(any(c.args[0][0] == "makepkg" for c in run_mock.call_args_list), run_mock.call_args_list)
                else:
                    substrate_mock.assert_not_called()
                    self.assertTrue(any(c.args[0] == ["makepkg", "--nodeps", "--noconfirm"] for c in run_mock.call_args_list))
                self.assertEqual(candidate.read_bytes(), b"native package")
                self.assertEqual(payload.call_args.args[2], 1234)
                report = json.loads((output / "pacman-candidate.json").read_text())
                self.assertEqual(report["source_commit"], "a" * 40)
                self.assertEqual(report["file"], "painted-wolf-code-1.2.3-2-x86_64.pkg.tar.zst")
                self.assertEqual(report["sha256"], hashlib.sha256(b"native package").hexdigest())
                self.assertEqual(report["bytes"], len(b"native package"))
                self.assertEqual(report["sealed_payload_sha256"], hashlib.sha256(b"sealed fixture").hexdigest())
                self.assertEqual(
                    report["substrate"],
                    {"distribution": "pinned fixture"} if container else
                    {"distribution": "native host", "native_cpu": "x86_64", "desktop_qualified": False},
                )
                self.assertFalse(report["published"])

    def test_versions_preserve_release_and_reject_ambiguous_prerelease_ordering(self):
        self.assertEqual(pacman_package_version(parse("1.2.3")), "1.2.3")
        self.assertEqual(pacman_package_version(parse("1.2.3-rc6")), "1.2.3pre.rc6")
        self.assertEqual(pacman_package_version(parse("1.2.3-beta.12+source")), "1.2.3pre.beta.12")
        for version in ["1.2.3-4", "1.2.3-rc.x", "1.2.3-custom", "1.2.3-rc;touch /tmp/invalid"]:
            with self.subTest(version=version), self.assertRaises(ValueError):
                pacman_package_version(parse(version))

    def test_generated_recipe_copies_exact_bytes_modes_and_unicode_paths(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            tree = root / "tree"
            binary = tree / "opt/painted-wolf-code/bin/pw"
            binary.parent.mkdir(parents=True)
            binary.write_bytes(b"sealed\x00executable")
            binary.chmod(0o755)
            bootstrap = tree / 'usr/libexec/painted-wolf-code/pw-launch'
            bootstrap.parent.mkdir(parents=True)
            bootstrap.write_bytes(b'sealed bootstrap')
            bootstrap.chmod(0o4755)
            document = tree / "usr/share/doc/painted-wolf-code/Unicode λ with spaces"
            document.parent.mkdir(parents=True)
            document.write_text("retained notices")
            document.chmod(0o644)
            link = tree / "usr/pw-link"
            link.symlink_to("../opt/painted-wolf-code/bin/pw")
            service = tree / "etc/init.d/paintedwolf-vault-identity"
            service.parent.mkdir(parents=True)
            service.write_text("#!/sbin/openrc-run\n")
            service.chmod(0o755)
            payload = root / "payload.tar.xz"
            write_payload(tree, payload, 1234)
            before = hashlib.sha256(payload.read_bytes()).hexdigest()
            binary.touch()
            write_payload(tree, root / "second.tar.xz", 1234)
            self.assertEqual(before, hashlib.sha256((root / "second.tar.xz").read_bytes()).hexdigest())
            text = recipe(ROOT, payload, "aarch64", "1.2.3-rc6")
            recipe_path = root / "PKGBUILD"
            recipe_path.write_text(text)
            source = root / "src"
            source.mkdir()
            with tarfile.open(payload) as archive:
                self.assertTrue(all(member.uid == member.gid == 0 for member in archive))
                archive.extractall(source, filter='data')
            self.assertEqual((source / 'payload' / bootstrap.relative_to(tree)).stat().st_mode & 0o7777, 0o755)
            installed = root / "package"
            installed.mkdir()
            result = subprocess.run(["bash", "-c", 'source "$1"; srcdir="$2"; pkgdir="$3"; package',
                                     "fixture", str(recipe_path), str(source), str(installed)],
                                    capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual((installed / binary.relative_to(tree)).read_bytes(), binary.read_bytes())
            self.assertEqual((installed / binary.relative_to(tree)).stat().st_mode & 0o777, 0o755)
            self.assertEqual((installed / bootstrap.relative_to(tree)).stat().st_mode & 0o7777, 0o4755)
            self.assertEqual((installed / bootstrap.relative_to(tree)).read_bytes(), bootstrap.read_bytes())
            self.assertEqual((installed / document.relative_to(tree)).read_bytes(), document.read_bytes())
            self.assertEqual((installed / document.relative_to(tree)).stat().st_mode & 0o777, 0o644)
            self.assertEqual((installed / service.relative_to(tree)).read_bytes(), service.read_bytes())
            self.assertEqual((installed / service.relative_to(tree)).stat().st_mode & 0o777, 0o755)
            self.assertEqual((installed / "usr/pw-link").readlink().as_posix(), "../opt/painted-wolf-code/bin/pw")
            self.assertIn(before, text)
            self.assertIn("'!strip' '!debug' '!lto'", text)
            self.assertIn("arch=(aarch64)", text)
            self.assertIn("'!zipman' '!purge' 'libtool' 'staticlibs' 'emptydirs' 'docs'", text)
            with self.assertRaises(ValueError):
                recipe(ROOT, payload, "any", "1.2.3")

    def test_install_hook_is_a_hashed_makepkg_input(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for relative in ["packaging/linux/arch/PKGBUILD.in", "packaging/linux/dependencies.json", "packaging/linux/payload.json",
                             "lycaon/internal/platformfloor/linux_floor.txt", "RELEASE_BUILD"]:
                destination = root / relative
                destination.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(ROOT / relative, destination)
            hook = root / "packaging/linux/arch/painted-wolf-code.install"
            hook.write_text("post_install() { :; }\n")
            payload = root / "payload.tar.xz"
            payload.write_bytes(b"payload")
            generated = root / "PKGBUILD"
            generated.write_text(recipe(root, payload, "x86_64", "1.2.3"))
            result = subprocess.run(["bash", "-c", 'source "$1"; printf "%s\\n" "$install" "${source[@]}" "${sha256sums[@]}"',
                                     "fixture", str(generated)], capture_output=True, text=True, check=True)
            self.assertEqual(result.stdout.splitlines(), [hook.name, payload.name, hook.name,
                             hashlib.sha256(payload.read_bytes()).hexdigest(),
                             hashlib.sha256(hook.read_bytes()).hexdigest()])

    def test_incomplete_and_escaping_payloads_fail_before_construction(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            tree = root / "tree"
            (tree / "usr").mkdir(parents=True)
            with self.assertRaisesRegex(ValueError, "incomplete"):
                validate_resources(tree)
            (tree / "usr/escape").symlink_to("../../../outside")
            with self.assertRaisesRegex(ValueError, "escapes"):
                write_payload(tree, root / "invalid.tar.xz", 1234)
