"""Interrupted Linux repository publications and withdrawals recover on retry."""

from __future__ import annotations

import json
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest.mock import patch

from scripts.linux_release import (native_repositories, pacman_repository, release_repositories,
                                   repository_r2, repository_withdrawal)
from scripts.linux_release.openpgp import ephemeral
from scripts.linux_release.repository_objects import encoded
from scripts.linux_release.repository_operations import identity
from scripts.verification_tests.distribution import native_repository_fixtures, pacman_repository_fixtures
from scripts.verification_tests.distribution.native_repository_fixtures import PACKAGE, inputs, manifest
from scripts.verification_tests.distribution.repository_fixture_support import halt_distribution, native_tools

ORIGIN = "https://rehearsal.example.invalid"
PREFIX = "release-system-tests/retry-recovery"
SOURCE = "f" * 40


class RehearsalOrigin:
    """Isolated in-memory rehearsal transport supporting injected interruption points."""

    def __init__(self, prefix: str = PREFIX):
        self.prefix = prefix
        self.objects: dict[str, bytes] = {}
        self.fail_before_put: str | None = None
        self.fail_after_put: str | None = None
        self.fail_readback: str | None = None

    def current(self, key: str, directory: Path | None = None):
        return json.loads(self.objects[key]) if key in self.objects else None

    def put(self, key: str, source: Path, mutable: bool = False):
        if self.fail_before_put and key.endswith(self.fail_before_put):
            raise OSError(f"interrupted before upload of {key}")
        raw = source.read_bytes()
        if not mutable and self.objects.get(key, raw) != raw:
            raise ValueError("immutable collision")
        self.objects[key] = raw
        if self.fail_after_put and key.endswith(self.fail_after_put):
            raise OSError(f"interrupted after upload of {key}")

    def public_bytes(self, url: str, source: Path, mutable: bool = False):
        key = url.removeprefix(ORIGIN + "/")
        if self.fail_readback and key.endswith(self.fail_readback):
            raise OSError(f"interrupted during public readback of {key}")
        if self.objects.get(key) != source.read_bytes():
            raise ValueError("public bytes differ")

    def prefixes(self, prefix: str) -> list[str]:
        return sorted(key.removesuffix("generation.json") for key in self.objects
                      if key.startswith(prefix) and key.endswith("/generation.json"))

    def fetch(self, base_url: str, row: dict, directory: Path):
        for item in row["receipt"]["objects"]:
            target = directory / item["path"]
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(self.objects[f"{self.prefix}/generations/{row['replacement']}/{item['path']}"])
        (directory / "generation.json").write_bytes(encoded(row["receipt"]))

    def read(self, base_url: str, row: dict, generation: str, path: str) -> bytes:
        return self.objects[f"{self.prefix}/generations/{generation}/{path}"]


def single_linux_platform_catalog(directory: Path) -> Path:
    root = Path(__file__).resolve().parents[3]
    value = json.loads((root / "packaging/release-platforms.json").read_text())
    for row in value["platforms"]:
        if row["goos"] == "linux":
            row["publication"] = "public" if row["updater_key"] == "linux-x86_64" else "candidate"
    path = directory / "release-platforms.json"
    path.write_text(json.dumps(value))
    return path


class ReleaseRetryRecoveryTests(unittest.TestCase):
    """End-to-end retry recovery through release_repositories.publish for apt, dnf, and pacman."""

    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.work = Path(temporary.name)
        self.platforms = single_linux_platform_catalog(self.work)
        patcher = patch.object(release_repositories, "PLATFORMS", self.platforms)
        patcher.start()
        self.addCleanup(patcher.stop)

    def fixture_for(self, family: str, version: str, tag: str):
        if family == "pacman":
            catalog = pacman_repository_fixtures.trust(self.work / f"trust-{family}-{version}-{tag}")
            receipt, directory = pacman_repository_fixtures.generation(
                f"pacman-{version}-x86_64", self.work / f"gen-{family}-{version}-{tag}")
        else:
            catalog = native_repository_fixtures.trust(self.work / f"trust-{family}-{version}-{tag}")
            receipt, directory = native_repository_fixtures.generation(
                f"{family}-{version}", self.work / f"gen-{family}-{version}-{tag}")
        return catalog, receipt, directory

    def stage_release(self, family: str, receipt: dict, directory: Path, tag: str) -> tuple[list[Path], Path]:
        root = self.work / f"staged-{family}-{tag}"
        offer_name = "pacman-x86_64" if family == "pacman" else family
        offer_dir = root / "preview" / offer_name
        shutil.copytree(directory, offer_dir)
        withdrawal_dir = root / "preview" / f"{offer_name}-withdrawal"
        withdrawal_dir.mkdir(parents=True)
        empty = {**receipt, "packages": []}
        (withdrawal_dir / "generation.json").write_bytes(encoded(empty))
        index = [
            {"name": f"preview/{offer_name}", "family": family},
            {"name": f"preview/{offer_name}-withdrawal", "family": family},
        ]
        (root / "generations.json").write_text(json.dumps(index, indent=2) + "\n")
        artifacts = self.work / f"artifacts-{family}-{tag}"
        artifacts.mkdir(exist_ok=True)
        return [root], artifacts

    def run_publish(self, family: str, version: str, transport: RehearsalOrigin, tag: str):
        catalog, receipt, directory = self.fixture_for(family, version, tag)
        roots, artifacts = self.stage_release(family, receipt, directory, tag)

        def fake_public_packages(art_dir, ver, fam, plat=None):
            if fam != family:
                return {}
            result = {}
            for pkg in receipt["packages"]:
                name = Path(pkg["file"]).name
                result[name] = {
                    "path": directory / pkg["file"],
                    "sha256": pkg["sha256"],
                    "goarch": "amd64",
                    "architecture": "x86_64",
                }
            return result

        real_plan = release_repositories.plan

        def single_family_plan(art_dir, ver, src, plat=None, *, read_version=None, families=None):
            return real_plan(art_dir, ver, src, plat, read_version=read_version, families={family})

        with patch.object(release_repositories, "public_packages", side_effect=fake_public_packages), \
                patch.object(release_repositories, "plan", side_effect=single_family_plan):
            return release_repositories.publish(
                roots,
                artifacts,
                version,
                SOURCE,
                ["preview"],
                ORIGIN,
                lambda _source: None,
                retain=lambda *args, **kwargs: None,
                rehearsal=True,
                catalog=catalog,
                storage_prefix=PREFIX,
                transport=transport,
            ), receipt

    def test_publish_retry_recovers_before_and_after_current_upload(self):
        native_tools("rpm", "rpmkeys", "gpg")
        for family in ("deb", "rpm", "pacman"):
            state_key = (f"{PREFIX}/channels/pacman/preview/x86_64/current.json"
                         if family == "pacman" else f"{PREFIX}/channels/{family}/preview/current.json")
            pending_key = state_key.removesuffix("current.json") + "pending.json"
            for interruption in ("before_current", "after_current"):
                with self.subTest(family=family, interruption=interruption):
                    transport = RehearsalOrigin()
                    [first], first_receipt = self.run_publish(family, "0.0.1", transport, f"{interruption}-v1")
                    first_gen = identity(first_receipt)
                    self.assertEqual(first["generation"], first_gen)
                    self.assertEqual(transport.current(pending_key)["state"], "completed")

                    if interruption == "before_current":
                        transport.fail_before_put = "/current.json"
                    else:
                        transport.fail_readback = "/current.json"

                    with self.assertRaises(OSError):
                        self.run_publish(family, "0.0.2", transport, f"{interruption}-v2-fail")

                    self.assertEqual(transport.current(pending_key)["state"], "pending")
                    if interruption == "before_current":
                        self.assertEqual(transport.current(state_key)["generation"], first_gen)
                    else:
                        self.assertNotEqual(transport.current(state_key)["generation"], first_gen)
                        self.assertEqual(transport.current(state_key)["previous"], first_gen)

                    transport.fail_before_put = None
                    transport.fail_readback = None
                    [second], second_receipt = self.run_publish(family, "0.0.2", transport, f"{interruption}-v2-retry")
                    second_gen = identity(second_receipt)
                    self.assertEqual(second["generation"], second_gen)
                    self.assertEqual(second["previous"], first_gen)
                    pending = transport.current(pending_key)
                    self.assertEqual(pending["state"], "completed")
                    self.assertEqual(pending["plan"]["generation"], second_gen)
                    self.assertEqual(pending["plan"]["expected"], first_gen)

    def test_publish_refuses_foreign_pending_plan_after_current_upload(self):
        native_tools("rpm", "rpmkeys", "gpg")
        for family in ("deb", "rpm", "pacman"):
            state_key = (f"{PREFIX}/channels/pacman/preview/x86_64/current.json"
                         if family == "pacman" else f"{PREFIX}/channels/{family}/preview/current.json")
            pending_key = state_key.removesuffix("current.json") + "pending.json"
            with self.subTest(family=family):
                transport = RehearsalOrigin()
                transport.fail_readback = "/current.json"
                with self.assertRaises(OSError):
                    self.run_publish(family, "0.0.1", transport, "foreign-v1-fail")
                self.assertEqual(transport.current(pending_key)["state"], "pending")
                self.assertIsNotNone(transport.current(state_key))
                transport.fail_readback = None
                before = dict(transport.objects)
                with self.assertRaisesRegex(ValueError, "requires exact operation recovery"):
                    self.run_publish(family, "0.0.2", transport, "foreign-v2-refused")
                self.assertEqual(transport.objects, before)


class WithdrawalRetryRecoveryTests(unittest.TestCase):
    """Withdrawal retries complete pending activation plans after current.json upload."""

    @classmethod
    def setUpClass(cls):
        native_tools("dpkg-deb", "apt-ftparchive", "rpm", "rpmsign", "rpmkeys", "createrepo_c", "gpg", "gpgv")
        cls.temporary = tempfile.TemporaryDirectory()
        cls.catalog = ephemeral(Path(cls.temporary.name) / "trust")
        cls.private = cls.catalog.parent / "rehearsal-secret.asc"

    @classmethod
    def tearDownClass(cls):
        cls.temporary.cleanup()

    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.work = Path(temporary.name)
        self.inputs = inputs(self.work)

    def assemble(self, family: str, version: str, destination: Path):
        selected = manifest(family, self.inputs, version=version)
        return native_repositories.assemble(
            family, selected, self.inputs, destination, "preview",
            self.catalog, self.private, rehearsal=True, package=PACKAGE,
        ), destination

    def test_withdrawal_retry_after_replacement_current_upload_completes_pending_plan(self):
        for family in ("deb", "rpm"):
            with self.subTest(family=family):
                origin = RehearsalOrigin()
                published = {}
                for version in ("1.2.2", "1.2.3"):
                    receipt, directory = self.assemble(family, version, self.work / f"{family}-{version}")
                    expected = published["1.2.2"]["generation"] if published else None
                    published[version] = repository_r2.publish_r2(
                        receipt, directory, self.catalog, PREFIX, ORIGIN, expected, True, transport=origin
                    )
                options = {"rehearsal": True, "catalog": self.catalog, "storage_prefix": PREFIX}
                plan = halt_distribution("1.2.3", "1.2.2", channels=("preview",))
                rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                signed = self.work / f"{family}-signed"
                signed.mkdir()
                prepared = repository_withdrawal.resign(
                    rows, ORIGIN, signed, self.private, fetch=origin.fetch, read=origin.read, **options
                )

                origin.fail_readback = "/current.json"
                with self.assertRaisesRegex(ValueError, "needs a retry"):
                    repository_withdrawal.apply(
                        prepared, ORIGIN, signed=signed if family == "deb" else None,
                        fetch=origin.fetch, transport=origin, **options
                    )

                state_key = f"{PREFIX}/channels/{family}/preview/current.json"
                pending_key = f"{PREFIX}/channels/{family}/preview/pending.json"
                self.assertEqual(origin.current(state_key)["operation"], "withdraw")
                self.assertEqual(origin.current(state_key)["version"], "1.2.2")
                self.assertEqual(origin.current(pending_key)["state"], "pending")

                origin.fail_readback = None
                retry_rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                withdraw_rows = [row for row in retry_rows if row["action"] == "withdraw"]
                self.assertEqual(len(withdraw_rows), 1)
                self.assertFalse(withdraw_rows[0]["resign"])
                retry_signed = self.work / f"{family}-retry-signed"
                retry_signed.mkdir()
                retry_prepared = repository_withdrawal.resign(
                    retry_rows, ORIGIN, retry_signed, self.private, fetch=origin.fetch, read=origin.read, **options
                )
                repository_withdrawal.apply(
                    retry_prepared, ORIGIN, signed=retry_signed if family == "deb" else None,
                    fetch=origin.fetch, transport=origin, **options
                )
                self.assertEqual(origin.current(pending_key)["state"], "completed")
                # Subsequent prepare now keeps the completed withdrawal.
                after_rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                self.assertTrue(all(row["action"] == "keep" for row in after_rows))
                # Future release on this channel is no longer blocked.
                receipt_next, dir_next = self.assemble(family, "1.2.4", self.work / f"{family}-1.2.4")
                next_state = repository_r2.publish_r2(
                    receipt_next, dir_next, self.catalog, PREFIX, ORIGIN,
                    origin.current(state_key)["generation"], True, transport=origin
                )
                self.assertEqual(next_state["version"], "1.2.4")

    def test_first_release_pacman_withdrawal_retry_after_current_upload_completes_pending_plan(self):
        origin = RehearsalOrigin()
        destination = self.work / "pacman-preview-withdrawal"
        empty = pacman_repository.assemble(
            {"format_version": 1, "source_commit": SOURCE, "version": "1.2.3", "architecture": "x86_64", "packages": []},
            self.work, destination, "preview", self.catalog, self.private, True,
        )
        offer = {**empty, "packages": [{"file": "painted-wolf-code.pkg.tar.zst", "sha256": "0" * 64}],
                 "inventory_sha256": "0" * 64}
        release_repositories.retain_withdrawal(
            empty, offer, destination, ORIGIN, lambda _s: None,
            rehearsal=True, catalog=self.catalog, storage_prefix=PREFIX, transport=origin,
        )
        state_key = release_repositories.channel_key(offer, storage_prefix=PREFIX)
        pending_key = state_key.removesuffix("current.json") + "pending.json"
        origin.objects[state_key] = encoded({
            "format_version": 1, "operation": "publish", "generation": identity(offer), "previous": None,
            **{key: offer[key] for key in ("family", "channel", "architecture", "version", "source_commit",
                                           "packages", "inventory_sha256", "signing_generation",
                                           "key_fingerprint", "rehearsal")},
        })
        options = {"rehearsal": True, "catalog": self.catalog, "storage_prefix": PREFIX}
        plan = halt_distribution("1.2.3", None, channels=("preview",))
        rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)

        origin.fail_readback = "/current.json"
        with self.assertRaisesRegex(ValueError, "needs a retry"):
            repository_withdrawal.apply(rows, ORIGIN, fetch=origin.fetch, transport=origin, **options)

        self.assertEqual(origin.current(state_key)["operation"], "withdraw")
        self.assertEqual(origin.current(state_key)["packages"], [])
        self.assertEqual(origin.current(pending_key)["state"], "pending")

        origin.fail_readback = None
        retry_rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
        withdraw_rows = [row for row in retry_rows if row["action"] == "withdraw"]
        self.assertEqual(len(withdraw_rows), 1)
        repository_withdrawal.apply(retry_rows, ORIGIN, fetch=origin.fetch, transport=origin, **options)
        self.assertEqual(origin.current(pending_key)["state"], "completed")
        after_rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
        self.assertTrue(all(row["action"] == "keep" for row in after_rows))


if __name__ == "__main__":
    unittest.main()
