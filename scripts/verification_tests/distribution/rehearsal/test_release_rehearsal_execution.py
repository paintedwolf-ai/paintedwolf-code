"""The release rehearsal runs the release's own scripts and requires each seeded fault to be refused."""
import base64
import hashlib
import io
import json
import os
from pathlib import Path
import plistlib
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

from release_assembly import artifact_limits as limits
from release_assembly import rehearsal
from scripts.release_assembly.refusal import RefusalError
from updater_signature import rehearsal_signature, require_version, signed_version


class FixtureKey:
    """Version-bound signature documents without a signer; verification is replaced alongside."""

    public = "fixture public key"

    def sign(self, path, version):
        return rehearsal_signature(version, path.name)


class LimitTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.limits = self.root / "limits.json"
        self.limits.write_text(json.dumps({"format_version": 1, "max_download_bytes": 4096, "max_expanded_bytes": 64,
                                           "max_archive_entries": 4}))

    def archive(self, *entries):
        path = self.root / "Product.app.tar.gz"
        with tarfile.open(path, "w:gz") as archive:
            for name, kind, value in entries:
                entry = tarfile.TarInfo(name)
                if kind == "file":
                    entry.size = len(value)
                    archive.addfile(entry, io.BytesIO(value))
                else:
                    entry.type, entry.linkname = tarfile.SYMTYPE, value
                    archive.addfile(entry)
        return path

    def check(self, path, version="1.1.0", platform="darwin-aarch64"):
        limits.check(path, version, platform, self.limits)

    def test_a_bundle_with_its_product_version_passes(self):
        self.check(self.archive(("Product.app/Contents/Resources/release-version", "file", b"1.1.0\n"),
                                ("Product.app/Contents/Frameworks/Current", "link", "../Resources")))
        self.check(rehearsal.updater_archive(self.root / "rehearsal.app.tar.gz", "1.1.0"))

    def test_every_client_limit_and_bundle_rule_refuses(self):
        version = ("Product.app/Contents/Resources/release-version", "file", b"1.1.0\n")
        for entries, message in (
                ([("../escape", "file", b"")], "escapes the bundle"),
                ([("Product/file", "file", b"")], "one application bundle"),
                ([version, ("Other.app/file", "file", b"")], "more than one root"),
                ([version, ("Product.app/link", "link", "../../outside")], "leaves the bundle"),
                ([version, ("Product.app/large", "file", b"x" * 65)], "expansion limit"),
                ([version, version], "repeats"),
                ([("Product.app/Contents/Resources/release-version", "file", b"1.0.0\n")], "does not match the release")):
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                self.check(self.archive(*entries))

    def test_entry_count_limit_enforces_exact_boundary(self):
        version = ("Product.app/Contents/Resources/release-version", "file", b"1.1.0\n")
        at_limit = [version, ("Product.app/a", "file", b""), ("Product.app/b", "file", b""), ("Product.app/c", "file", b"")]
        self.check(self.archive(*at_limit))
        over_limit = [*at_limit, ("Product.app/d", "file", b"")]
        with self.assertRaisesRegex(ValueError, "expansion limit"):
            self.check(self.archive(*over_limit))

    def test_size_alone_decides_an_artifact_that_is_not_an_archive(self):
        installer = self.root / "Product.exe"
        installer.write_bytes(b"x" * 4096)
        self.check(installer, platform="windows-x86_64")
        installer.write_bytes(b"x" * 4097)
        with self.assertRaisesRegex(ValueError, "download limit"):
            self.check(installer, platform="windows-x86_64")

    def test_the_command_reports_a_refusal_and_its_status(self):
        script = str(limits.LIMITS.parents[1] / "scripts/release_assembly/artifact_limits.py")
        valid = rehearsal.updater_archive(self.root / "Valid.app.tar.gz", "1.1.0")
        ok = subprocess.run([sys.executable, script, "--artifact", str(valid), "--version", "1.1.0",
                             "--platform", "darwin-aarch64"], capture_output=True, text=True)
        self.assertEqual(ok.returncode, 0, ok.stderr)

        artifact = self.root / "Product.app.tar.gz"
        with artifact.open("wb") as sparse:
            sparse.truncate(json.loads(limits.LIMITS.read_text())["max_download_bytes"] + 1)
        result = subprocess.run([sys.executable, script, "--artifact", str(artifact), "--version", "1.1.0",
                                 "--platform", "darwin-aarch64"], capture_output=True, text=True)
        self.assertEqual(result.returncode, 1)
        self.assertIn("download limit", result.stderr)


class AssemblyTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))

    def test_a_seeded_fault_that_is_admitted_fails_the_rehearsal(self):
        self.assertEqual(
            rehearsal.refused(
                "fault",
                lambda: (_ for _ in ()).throw(RefusalError("download-limit-exceeded", "refused here")),
                expected="download-limit-exceeded",
            ),
            "refused here",
        )
        with self.assertRaisesRegex(ValueError, "unrelated same-type failure"):
            rehearsal.refused(
                "fault",
                lambda: (_ for _ in ()).throw(ValueError("unrelated same-type failure")),
                expected="download-limit-exceeded",
            )
        with self.assertRaisesRegex(RefusalError, "wrong reason"):
            rehearsal.refused(
                "fault",
                lambda: (_ for _ in ()).throw(RefusalError("other-reason", "wrong reason")),
                expected="download-limit-exceeded",
            )
        with self.assertRaisesRegex(ValueError, "admitted its seeded fault"):
            rehearsal.refused("fault", lambda: None, expected="download-limit-exceeded")
        with self.assertRaisesRegex(ValueError, "at least one non-empty reason code"):
            rehearsal.refused("fault", lambda: None, expected="")

    def test_assembly_fails_when_seeded_limit_check_raises_unrelated_value_error(self):
        real_check_limits = rehearsal.check_limits
        calls = 0

        def check_limits_with_unrelated_failure(artifact, release, platform):
            nonlocal calls
            calls += 1
            if calls == 1:
                return real_check_limits(artifact, release, platform)
            raise ValueError("unexpected setup failure on seeded limit check")

        with patch.object(rehearsal, "check_limits", side_effect=check_limits_with_unrelated_failure), \
             patch.object(rehearsal.feed_signing, "verify"):
            with self.assertRaisesRegex(ValueError, "unexpected setup failure on seeded limit check"):
                rehearsal.assembly(self.root, FixtureKey())

    def test_the_release_aggregate_assembles_every_public_platform_and_refuses_a_rebound_signature(self):
        verified = []
        with patch.object(rehearsal.feed_signing, "verify", side_effect=lambda path, signature, key: verified.append(
                (path.name, signed_version(signature), key))):
            checks = rehearsal.assembly(self.root, FixtureKey())
        release = rehearsal.version()
        self.assertEqual(checks["assembly"]["casks"], ["painted-wolf-code.rb", "painted-wolf-code@preview.rb"])
        self.assertEqual(verified, [(f"painted-wolf-code_v{release}_darwin-aarch64.app.tar.gz", release, FixtureKey.public)])
        self.assertIn("0.0.1", checks["assembly"]["seeded_signature_for_another_version"])
        self.assertIn("download limit", checks["limits"]["seeded_over_upload_limit"])

    def test_stable_and_preview_casks_declare_reciprocal_conflicts(self):
        script = str(rehearsal.ROOT / "scripts/release_assembly/render-cask.sh")
        sha = "a" * 64
        for token, channel, counterpart in (
            ("painted-wolf-code", "stable", "painted-wolf-code@preview"),
            ("painted-wolf-code@preview", "preview", "painted-wolf-code"),
        ):
            output = self.root / f"{token}.rb"
            subprocess.run(
                ["bash", script, "--token", token, "--channel", channel, "--version", "1.2.3",
                 "--sha256", sha, "--base-url", rehearsal.ORIGIN, "--output", str(output)],
                check=True, capture_output=True, text=True,
            )
            rendered = output.read_text()
            self.assertIn(f'conflicts_with cask: "{counterpart}"', rendered)
            self.assertNotIn(f'conflicts_with cask: "{token}"', rendered)
        mismatch = subprocess.run(
            ["bash", script, "--token", "painted-wolf-code", "--channel", "preview", "--version", "1.2.3",
             "--sha256", sha, "--base-url", rehearsal.ORIGIN, "--output", str(self.root / "bad.rb")],
            capture_output=True, text=True,
        )
        self.assertEqual(mismatch.returncode, 2)

    def test_rehearsal_signatures_bind_the_artifact_and_trusted_version(self):
        key = rehearsal.Key(self.root / "key")
        artifact = self.root / "artifact"
        artifact.write_bytes(b"artifact")
        version = "1.1.0"
        document = key.sign(artifact, version)
        rehearsal.feed_signing.verify(artifact, document, key.public)
        require_version(document, version, artifact.name)
        # The updater accepts prehashed Ed25519 signatures (ED).
        raw = base64.b64decode(document, validate=True)
        self.assertEqual(base64.b64decode(raw.splitlines()[1], validate=True)[:2], b"ED")
        self.assertFalse(list(self.root.glob("*.minisig")))

        other = "1.2.0"
        with self.assertRaises(ValueError):
            require_version(document, other, artifact.name)
        rebound = base64.b64encode(raw.replace(version.encode(), other.encode())).decode()
        require_version(rebound, other, artifact.name)
        with self.assertRaises(ValueError):
            rehearsal.feed_signing.verify(artifact, rebound, key.public)
        artifact.write_bytes(b"different artifact")
        with self.assertRaises(ValueError):
            rehearsal.feed_signing.verify(artifact, document, key.public)


class MacosTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.home = self.root / "home"
        self.home.mkdir()
        self.application = self.root / "Applications/Painted Wolf Code.app"
        self.taps = self.root / "taps"
        self.dmg = self.root / "Product.dmg"
        self.dmg.write_bytes(b"disk image")
        self.patches = [patch.object(rehearsal, "APPLICATION", self.application),
                        patch.dict(os.environ, {"HOME": str(self.home), "GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted"})]
        for item in self.patches:
            item.start()
            self.addCleanup(item.stop)

    def brew(self, uninstall_leaves=False, release=None, installed_version=None, installed_short=None):
        commands = []
        marker = self.home / ".config/paintedwolf/install-source.json"
        target_release = release or rehearsal.version()
        full_version = installed_version if installed_version is not None else target_release
        short_version = (
            installed_short
            if installed_short is not None
            else target_release.split("-", 1)[0].split("+", 1)[0]
        )

        def run(arguments, **_):
            commands.append(arguments)
            if arguments[:2] == ["brew", "tap-new"]:
                self.taps.mkdir(exist_ok=True)
            if arguments[:2] == ["brew", "--repository"]:
                return subprocess.CompletedProcess(arguments, 0, str(self.taps) + "\n")
            if arguments[:2] == ["bash", str(rehearsal.ROOT / "scripts/release_assembly/render-cask.sh")]:
                return subprocess.run(arguments, check=True, capture_output=True, text=True)
            if arguments[:3] == ["brew", "install", "--cask"]:
                cask = (self.taps / "Casks/painted-wolf-code@preview.rb").read_text()
                url = cask.split('url "', 1)[1].split('"', 1)[0].replace("#{version}", target_release)
                with __import__("urllib.request").request.urlopen(url) as response:
                    self.assertEqual(response.read(), self.dmg.read_bytes())
                (self.application / "Contents/Resources").mkdir(parents=True)
                (self.application / "Contents/Info.plist").write_bytes(plistlib.dumps({"CFBundleShortVersionString": short_version}))
                (self.application / "Contents/Resources/release-version").write_text(full_version + "\n")
                marker.parent.mkdir(parents=True, exist_ok=True)
                marker.write_text(json.dumps({"install_source": "homebrew_cask", "release_channel": "preview"}))
                marker.chmod(0o600)
            if arguments[:3] == ["brew", "uninstall", "--cask"] and not uninstall_leaves:
                marker.unlink(missing_ok=True)
                (self.application / "Contents/Resources/release-version").unlink(missing_ok=True)
                (self.application / "Contents/Resources").rmdir()
                (self.application / "Contents/Info.plist").unlink(missing_ok=True)
                (self.application / "Contents").rmdir()
                self.application.rmdir()
            return subprocess.CompletedProcess(arguments, 0, "")
        return commands, run

    def test_the_rendered_preview_cask_installs_the_built_image_and_uninstalls_cleanly(self):
        commands, run = self.brew()
        with patch.object(rehearsal, "run", side_effect=run):
            result = rehearsal.install_cask(self.dmg, rehearsal.version(), self.root / "work")
        self.assertEqual(result, {"token": "painted-wolf-code@preview", "installed_version": rehearsal.version(), "uninstalled": True})
        verbs = [command[1] for command in commands if command[0] == "brew"]
        self.assertEqual(verbs, ["tap-new", "--repository", "install", "uninstall", "untap"])
        cask = (self.taps / "Casks/painted-wolf-code@preview.rb").read_text()
        self.assertIn(hashlib.sha256(self.dmg.read_bytes()).hexdigest(), cask)

    def test_install_cask_accepts_matching_prerelease_and_short_version(self):
        release = "1.2.3-rc.2"
        commands, run = self.brew(release=release, installed_version="1.2.3-rc.2", installed_short="1.2.3")
        with patch.object(rehearsal, "run", side_effect=run):
            result = rehearsal.install_cask(self.dmg, release, self.root / "work-match")
        self.assertEqual(result["installed_version"], release)
        verbs = [command[1] for command in commands if command[0] == "brew"]
        self.assertEqual(verbs, ["tap-new", "--repository", "install", "uninstall", "untap"])

    def test_install_cask_rejects_mismatched_prerelease_version_and_cleans_up(self):
        release = "1.2.3-rc.2"
        commands, run = self.brew(release=release, installed_version="1.2.3-rc.1", installed_short="1.2.3")
        with patch.object(rehearsal, "run", side_effect=run), self.assertRaisesRegex(ValueError, "release-version"):
            rehearsal.install_cask(self.dmg, release, self.root / "work-bad-prerelease")
        verbs = [command[1] for command in commands if command[0] == "brew"]
        self.assertEqual(verbs[-2:], ["uninstall", "untap"])

    def test_install_cask_rejects_mismatched_short_version_and_cleans_up(self):
        release = "1.2.3-rc.2"
        commands, run = self.brew(release=release, installed_version="1.2.3-rc.2", installed_short="1.2.2")
        with patch.object(rehearsal, "run", side_effect=run), self.assertRaisesRegex(ValueError, "CFBundleShortVersionString"):
            rehearsal.install_cask(self.dmg, release, self.root / "work-bad-short")
        verbs = [command[1] for command in commands if command[0] == "brew"]
        self.assertEqual(verbs[-2:], ["uninstall", "untap"])

    def test_an_uninstall_that_leaves_the_app_fails_and_still_untaps(self):
        commands, run = self.brew(uninstall_leaves=True)
        with patch.object(rehearsal, "run", side_effect=run), self.assertRaisesRegex(ValueError, "left the app"):
            rehearsal.install_cask(self.dmg, rehearsal.version(), self.root / "work")
        self.assertEqual(commands[-1][:2], ["brew", "untap"])

    def test_the_install_rehearsal_needs_a_disposable_runner_without_the_product(self):
        with patch.dict(os.environ, {"RUNNER_ENVIRONMENT": "self-hosted"}), self.assertRaisesRegex(ValueError, "disposable hosted runner"):
            rehearsal.require_disposable_runner()
        (self.home / ".config/paintedwolf").mkdir(parents=True)
        with self.assertRaisesRegex(ValueError, "without the product installed"):
            rehearsal.require_disposable_runner()

    def test_the_unsigned_bundle_updater_meets_the_limits_and_its_disposable_signature_is_verified(self):
        app = self.root / "bundle/macos/Painted Wolf Code.app"
        app.mkdir(parents=True)
        rehearsal.updater_archive(app.parent / "Painted Wolf Code.app.tar.gz", rehearsal.version())
        commands = []
        with patch.object(rehearsal, "run", side_effect=lambda arguments, **_: commands.append(arguments)), \
             patch.object(rehearsal, "install_cask", return_value={"uninstalled": True}) as cask:
            result = rehearsal.macos(self.root / "work", app, self.dmg, "cHVibGlj")
        self.assertEqual(result["updater_signature"], "verified")
        self.assertIn("verify_updater_signature", commands[0])
        self.assertEqual((self.root / "work/public.key").read_text(), "cHVibGlj\n")
        cask.assert_called_once()


class CommandTests(unittest.TestCase):
    def test_a_receipt_records_the_checks_or_the_failure(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        with patch.object(rehearsal, "assembly", return_value={"limits": {"production": "passed"}}), \
             patch.object(rehearsal, "Key"), patch.object(rehearsal.sys, "argv", ["rehearsal", "assembly", "--receipt", str(root / "passed.json")]):
            rehearsal.main()
        self.assertEqual(json.loads((root / "passed.json").read_text())["result"], "passed")
        with patch.object(rehearsal, "assembly", side_effect=ValueError("seeded fault admitted")), \
             patch.object(rehearsal, "Key"), patch.object(rehearsal.sys, "argv", ["rehearsal", "assembly", "--receipt", str(root / "failed.json")]):
            with self.assertRaises(SystemExit):
                rehearsal.main()
        failed = json.loads((root / "failed.json").read_text())
        self.assertEqual((failed["result"], failed["published"]), ("failed", False))
        with patch.object(rehearsal.sys, "argv", ["rehearsal", "assembly", "--receipt", str(root / "failed.json")]), \
             self.assertRaises(SystemExit):
            rehearsal.main()

    def test_the_macos_stage_passes_its_bundle_and_key_through(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        arguments = ["rehearsal", "macos", "--app", str(root / "Product.app"), "--dmg", str(root / "Product.dmg"),
                     "--public-key", "cHVibGlj", "--receipt", str(root / "macos.json")]
        with patch.object(rehearsal, "macos", return_value={"cask": {"uninstalled": True}}) as stage, \
             patch.object(rehearsal.sys, "argv", arguments):
            rehearsal.main()
        self.assertEqual(stage.call_args.args[1:], ((root / "Product.app").resolve(), (root / "Product.dmg").resolve(), "cHVibGlj"))
        self.assertEqual(json.loads((root / "macos.json").read_text())["stage"], "macos")
