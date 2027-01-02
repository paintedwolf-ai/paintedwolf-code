"""Interrupted Linux repository publications and withdrawals recover on retry."""

from __future__ import annotations

import json
from pathlib import Path
import shutil
import tempfile
import unittest
from unittest.mock import patch

from scripts.linux_release import (native_repositories, pacman_r2, pacman_repository, release_repositories,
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
        if key not in self.objects:
            return None
        if directory is not None:
            # The file transport leaves its response in the caller's scratch directory.
            (directory / "remote-current.json").write_bytes(self.objects[key])
        return json.loads(self.objects[key])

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

    def public_optional_bytes(self, url: str) -> bytes | None:
        key = url.removeprefix(ORIGIN + "/")
        if self.fail_readback and key.endswith(self.fail_readback):
            raise OSError(f"interrupted during public readback of {key}")
        return self.objects.get(key)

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
                    self.assertEqual(transport.current(state_key)["generation"], second["generation"])
                    pending = transport.current(pending_key)
                    self.assertEqual(pending["state"], "completed")
                    self.assertEqual(pending["plan"]["generation"], second_gen)
                    self.assertEqual(pending["plan"]["expected"], first_gen)

    def run_publish_with_real_companion(self, family: str, version: str, transport: RehearsalOrigin, tag: str,
                                        catalog: Path, private: Path, inputs_dir: Path):
        root = self.work / f"staged-real-{family}-{tag}"
        offer_dir = root / "preview" / family
        withdrawal_dir = root / "preview" / f"{family}-withdrawal"
        selected = manifest(family, inputs_dir, version=version)
        receipt = native_repositories.assemble(
            family, selected, inputs_dir, offer_dir, "preview",
            catalog, private, rehearsal=True, package=PACKAGE,
        )
        (offer_dir / "generation.json").write_bytes(encoded(receipt))
        empty_manifest = {**selected, "packages": []}
        withdrawal_receipt = native_repositories.assemble(
            family, empty_manifest, inputs_dir, withdrawal_dir, "preview",
            catalog, private, rehearsal=True, package=PACKAGE, architectures=["amd64"],
        )
        (withdrawal_dir / "generation.json").write_bytes(encoded(withdrawal_receipt))
        index = [
            {"name": f"preview/{family}", "family": family},
            {"name": f"preview/{family}-withdrawal", "family": family},
        ]
        (root / "generations.json").write_text(json.dumps(index, indent=2) + "\n")
        artifacts = self.work / f"artifacts-real-{family}-{tag}"
        artifacts.mkdir(exist_ok=True)

        def fake_public_packages(art_dir, ver, fam, plat=None):
            if fam != family:
                return {}
            result = {}
            for pkg in receipt["packages"]:
                name = Path(pkg["file"]).name
                result[name] = {
                    "path": offer_dir / pkg["file"],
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
                [root],
                artifacts,
                version,
                SOURCE,
                ["preview"],
                ORIGIN,
                lambda _source: None,
                rehearsal=True,
                catalog=catalog,
                storage_prefix=PREFIX,
                transport=transport,
            ), receipt, withdrawal_receipt

    def test_publish_refuses_foreign_pending_plan_after_current_upload(self):
        native_tools("dpkg-deb", "apt-ftparchive", "rpm", "rpmsign", "rpmkeys", "createrepo_c", "gpg", "gpgv")
        catalog = ephemeral(self.work / "real-trust")
        private = catalog.parent / "rehearsal-secret.asc"
        inputs_dir = inputs(self.work / "real-inputs")
        for family in ("deb", "rpm", "pacman"):
            state_key = (f"{PREFIX}/channels/pacman/preview/x86_64/current.json"
                         if family == "pacman" else f"{PREFIX}/channels/{family}/preview/current.json")
            pending_key = state_key.removesuffix("current.json") + "pending.json"
            channel_prefix = f"{PREFIX}/channels/"
            with self.subTest(family=family):
                transport = RehearsalOrigin()
                transport.fail_readback = "/current.json"
                with self.assertRaises(OSError):
                    if family == "pacman":
                        self.run_publish(family, "0.0.1", transport, "foreign-v1-fail")
                    else:
                        self.run_publish_with_real_companion(
                            family, "0.0.1", transport, "foreign-v1-fail", catalog, private, inputs_dir
                        )
                self.assertEqual(transport.current(pending_key)["state"], "pending")
                self.assertIsNotNone(transport.current(state_key))
                transport.fail_readback = None
                before_keys = set(transport.objects)
                before_channels = {k: v for k, v in transport.objects.items() if k.startswith(channel_prefix)}
                with self.assertRaisesRegex(ValueError, "requires exact operation recovery"):
                    if family == "pacman":
                        self.run_publish(family, "0.0.2", transport, "foreign-v2-refused")
                    else:
                        self.run_publish_with_real_companion(
                            family, "0.0.2", transport, "foreign-v2-refused", catalog, private, inputs_dir
                        )
                after_channels = {k: v for k, v in transport.objects.items() if k.startswith(channel_prefix)}
                self.assertEqual(after_channels, before_channels)
                added = set(transport.objects) - before_keys
                if family == "pacman":
                    self.assertEqual(added, set())
                else:
                    # Immutable companion retention precedes channel activation refusal,
                    # leaving every protected channel object byte-for-byte unchanged.
                    self.assertTrue(added)
                    self.assertTrue(any(k.startswith(f"{PREFIX}/generations/") for k in added))
                    self.assertTrue(any(k.startswith(f"{PREFIX}/withdrawal-generations/") for k in added))
                    self.assertTrue(
                        all(k.startswith((f"{PREFIX}/generations/", f"{PREFIX}/withdrawal-generations/")) for k in added)
                    )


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

    def test_withdrawal_retry_before_current_upload_resumes_first_generation(self):
        for family in ("deb", "rpm"):
            for stop_point in ("after_pending", "before_current"):
                with self.subTest(family=family, stop_point=stop_point):
                    origin = RehearsalOrigin()
                    published = {}
                    for version in ("1.2.2", "1.2.3"):
                        receipt, directory = self.assemble(
                            family, version, self.work / f"{family}-{stop_point}-{version}"
                        )
                        expected = published["1.2.2"]["generation"] if published else None
                        published[version] = repository_r2.publish_r2(
                            receipt, directory, self.catalog, PREFIX, ORIGIN, expected, True, transport=origin
                        )
                    halted_gen = published["1.2.3"]["generation"]
                    options = {"rehearsal": True, "catalog": self.catalog, "storage_prefix": PREFIX}
                    plan = halt_distribution("1.2.3", "1.2.2", channels=("preview",))

                    rows1 = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                    signed1 = self.work / f"{family}-{stop_point}-signed1"
                    signed1.mkdir()
                    prepared1 = repository_withdrawal.resign(
                        rows1, ORIGIN, signed1, self.private, fetch=origin.fetch, read=origin.read, **options
                    )
                    [withdraw1] = [row for row in prepared1 if row["action"] == "withdraw"]
                    first_replacement_id = withdraw1["replacement"]

                    if stop_point == "after_pending":
                        origin.fail_after_put = "/pending.json"
                    else:
                        origin.fail_before_put = "/current.json"
                    with self.assertRaisesRegex(ValueError, "needs a retry"):
                        repository_withdrawal.apply(
                            prepared1, ORIGIN, signed=signed1 if family == "deb" else None,
                            fetch=origin.fetch, transport=origin, **options
                        )

                    state_key = f"{PREFIX}/channels/{family}/preview/current.json"
                    pending_key = f"{PREFIX}/channels/{family}/preview/pending.json"
                    self.assertEqual(origin.current(state_key)["generation"], halted_gen)
                    self.assertEqual(origin.current(pending_key)["state"], "pending")
                    self.assertEqual(origin.current(pending_key)["plan"]["generation"], first_replacement_id)

                    origin.fail_after_put = None
                    origin.fail_before_put = None
                    # Fresh prepare + fresh resign + apply on run 2 must reuse first_replacement_id.
                    rows2 = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                    [withdraw2] = [row for row in rows2 if row["action"] == "withdraw"]
                    self.assertEqual(withdraw2["replacement"], first_replacement_id)
                    self.assertFalse(withdraw2["resign"])
                    signed2 = self.work / f"{family}-{stop_point}-signed2"
                    signed2.mkdir()
                    prepared2 = repository_withdrawal.resign(
                        rows2, ORIGIN, signed2, self.private, fetch=origin.fetch, read=origin.read, **options
                    )
                    repository_withdrawal.apply(
                        prepared2, ORIGIN, signed=signed2 if family == "deb" else None,
                        fetch=origin.fetch, transport=origin, **options
                    )

                    self.assertEqual(origin.current(state_key)["generation"], first_replacement_id)
                    self.assertEqual(origin.current(pending_key)["state"], "completed")
                    self.assertEqual(origin.current(pending_key)["plan"]["generation"], first_replacement_id)
                    gen_marker = origin.current(f"{PREFIX}/withdrawn/{halted_gen}.json")
                    ver_marker = origin.current(f"{PREFIX}/withdrawn-versions/{family}/preview/all/1.2.3.json")
                    self.assertEqual(gen_marker["replacement_generation"], first_replacement_id)
                    self.assertEqual(ver_marker["replacement_generation"], first_replacement_id)

                    receipt_next, dir_next = self.assemble(
                        family, "1.2.4", self.work / f"{family}-{stop_point}-1.2.4"
                    )
                    next_state = repository_r2.publish_r2(
                        receipt_next, dir_next, self.catalog, PREFIX, ORIGIN,
                        first_replacement_id, True, transport=origin
                    )
                    self.assertEqual(next_state["version"], "1.2.4")

    def test_first_release_pacman_withdrawal_retry_before_current_upload(self):
        for stop_point in ("after_pending", "before_current"):
            with self.subTest(stop_point=stop_point):
                origin = RehearsalOrigin()
                destination = self.work / f"pacman-{stop_point}-withdrawal"
                empty = pacman_repository.assemble(
                    {"format_version": 1, "source_commit": SOURCE, "version": "1.2.3",
                     "architecture": "x86_64", "packages": []},
                    self.work, destination, "preview", self.catalog, self.private, True,
                )
                offer = {**empty, "packages": [{"file": "painted-wolf-code.pkg.tar.zst", "sha256": "0" * 64}],
                         "inventory_sha256": "0" * 64}
                release_repositories.retain_withdrawal(
                    empty, offer, destination, ORIGIN, lambda _s: None,
                    rehearsal=True, catalog=self.catalog, storage_prefix=PREFIX, transport=origin,
                )
                halted_gen = identity(offer)
                empty_gen = identity(empty)
                state_key = release_repositories.channel_key(offer, storage_prefix=PREFIX)
                pending_key = state_key.removesuffix("current.json") + "pending.json"
                origin.objects[state_key] = encoded({
                    "format_version": 1, "operation": "publish", "generation": halted_gen, "previous": None,
                    **{key: offer[key] for key in ("family", "channel", "architecture", "version", "source_commit",
                                                   "packages", "inventory_sha256", "signing_generation",
                                                   "key_fingerprint", "rehearsal")},
                })
                options = {"rehearsal": True, "catalog": self.catalog, "storage_prefix": PREFIX}
                plan = halt_distribution("1.2.3", None, channels=("preview",))
                rows1 = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)

                if stop_point == "after_pending":
                    origin.fail_after_put = "/pending.json"
                else:
                    origin.fail_before_put = "/current.json"
                with self.assertRaisesRegex(ValueError, "needs a retry"):
                    repository_withdrawal.apply(rows1, ORIGIN, fetch=origin.fetch, transport=origin, **options)

                self.assertEqual(origin.current(state_key)["generation"], halted_gen)
                self.assertEqual(origin.current(pending_key)["state"], "pending")
                self.assertEqual(origin.current(pending_key)["plan"]["generation"], empty_gen)

                origin.fail_after_put = None
                origin.fail_before_put = None
                rows2 = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                [withdraw2] = [row for row in rows2 if row["action"] == "withdraw"]
                self.assertEqual(withdraw2["replacement"], empty_gen)
                repository_withdrawal.apply(rows2, ORIGIN, fetch=origin.fetch, transport=origin, **options)

                self.assertEqual(origin.current(state_key)["generation"], empty_gen)
                self.assertEqual(origin.current(pending_key)["state"], "completed")
                gen_marker = origin.current(f"{PREFIX}/withdrawn/{halted_gen}.json")
                ver_marker = origin.current(f"{PREFIX}/withdrawn-versions/pacman/preview/x86_64/1.2.3.json")
                self.assertEqual(gen_marker["replacement_generation"], empty_gen)
                self.assertEqual(ver_marker["replacement_generation"], empty_gen)

    def test_withdrawal_retry_refuses_different_last_good_after_pending_stop(self):
        origin = RehearsalOrigin()
        published = {}
        for version in ("1.2.1", "1.2.2", "1.2.3"):
            receipt, directory = self.assemble("deb", version, self.work / f"deb-diffgood-{version}")
            prev = {"1.2.1": None, "1.2.2": published.get("1.2.1", {}).get("generation"),
                    "1.2.3": published.get("1.2.2", {}).get("generation")}[version]
            published[version] = repository_r2.publish_r2(
                receipt, directory, self.catalog, PREFIX, ORIGIN, prev, True, transport=origin
            )
        options = {"rehearsal": True, "catalog": self.catalog, "storage_prefix": PREFIX}
        plan_122 = halt_distribution("1.2.3", "1.2.2", channels=("preview",))
        rows1 = repository_withdrawal.prepare(plan_122, base_url=ORIGIN, transport=origin, **options)
        signed1 = self.work / "deb-diffgood-signed1"
        signed1.mkdir()
        prepared1 = repository_withdrawal.resign(
            rows1, ORIGIN, signed1, self.private, fetch=origin.fetch, read=origin.read, **options
        )
        origin.fail_after_put = "/pending.json"
        with self.assertRaisesRegex(ValueError, "needs a retry"):
            repository_withdrawal.apply(
                prepared1, ORIGIN, signed=signed1, fetch=origin.fetch, transport=origin, **options
            )
        origin.fail_after_put = None
        before = dict(origin.objects)
        plan_121 = halt_distribution("1.2.3", "1.2.1", channels=("preview",))
        with self.assertRaisesRegex(ValueError, "requires exact operation recovery"):
            repository_withdrawal.prepare(plan_121, base_url=ORIGIN, transport=origin, **options)
        self.assertEqual(origin.objects, before)

    def test_repeated_halt_keeps_channel_with_unrelated_later_pending_release(self):
        origin = RehearsalOrigin()
        published = {}
        for family in ("deb", "rpm"):
            for version in ("1.2.2", "1.2.3"):
                receipt, directory = self.assemble(family, version, self.work / f"later-pend-{family}-{version}")
                expected = published[(family, "1.2.2")]["generation"] if version == "1.2.3" else None
                published[(family, version)] = repository_r2.publish_r2(
                    receipt, directory, self.catalog, PREFIX, ORIGIN, expected, True, transport=origin
                )
        options = {"rehearsal": True, "catalog": self.catalog, "storage_prefix": PREFIX}
        plan = halt_distribution("1.2.3", "1.2.2", channels=("preview",))
        # Complete halt of 1.2.3 on deb/preview only (rpm/preview stays on 1.2.3).
        rows_deb = [row for row in repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                    if row["family"] == "deb"]
        signed = self.work / "later-pend-signed"
        signed.mkdir()
        prepared_deb = repository_withdrawal.resign(
            rows_deb, ORIGIN, signed, self.private, fetch=origin.fetch, read=origin.read, **options
        )
        repository_withdrawal.apply(
            prepared_deb, ORIGIN, signed=signed, fetch=origin.fetch, transport=origin, **options
        )
        deb_state_key = f"{PREFIX}/channels/deb/preview/current.json"
        deb_pending_key = f"{PREFIX}/channels/deb/preview/pending.json"
        restored_deb_gen = origin.current(deb_state_key)["generation"]
        self.assertEqual(origin.current(deb_pending_key)["state"], "completed")

        # Now start publishing 1.2.4 on deb/preview and stop before current.json upload.
        receipt_124, dir_124 = self.assemble("deb", "1.2.4", self.work / "later-pend-deb-1.2.4")
        origin.fail_before_put = "/current.json"
        with self.assertRaises(OSError):
            repository_r2.publish_r2(
                receipt_124, dir_124, self.catalog, PREFIX, ORIGIN, restored_deb_gen, True, transport=origin
            )
        origin.fail_before_put = None
        self.assertEqual(origin.current(deb_pending_key)["state"], "pending")
        self.assertEqual(origin.current(deb_pending_key)["plan"]["operation"], "publish")
        self.assertNotEqual(origin.current(deb_pending_key)["plan"]["generation"], restored_deb_gen)
        deb_pending_before = origin.objects[deb_pending_key]

        # Re-running halt of 1.2.3 must keep deb/preview and still withdraw rpm/preview.
        rows_again = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
        deb_row = next(row for row in rows_again if row["family"] == "deb" and row["channel"] == "preview")
        rpm_row = next(row for row in rows_again if row["family"] == "rpm" and row["channel"] == "preview")
        self.assertEqual(deb_row["action"], "keep")
        self.assertEqual(rpm_row["action"], "withdraw")
        repository_withdrawal.apply(rows_again, ORIGIN, fetch=origin.fetch, transport=origin, **options)
        self.assertEqual(origin.objects[deb_pending_key], deb_pending_before)
        self.assertEqual(origin.current(f"{PREFIX}/channels/rpm/preview/current.json")["version"], "1.2.2")

    def test_halt_finishes_after_publish_stopped_past_current_upload(self):
        for family in ("deb", "rpm"):
            with self.subTest(family=family):
                origin = RehearsalOrigin()
                r122, d122 = self.assemble(family, "1.2.2", self.work / f"pub-stop-{family}-1.2.2")
                s122 = repository_r2.publish_r2(
                    r122, d122, self.catalog, PREFIX, ORIGIN, None, True, transport=origin
                )
                r123, d123 = self.assemble(family, "1.2.3", self.work / f"pub-stop-{family}-1.2.3")
                origin.fail_readback = "/current.json"
                with self.assertRaises(OSError):
                    repository_r2.publish_r2(
                        r123, d123, self.catalog, PREFIX, ORIGIN, s122["generation"], True, transport=origin
                    )
                origin.fail_readback = None

                state_key = f"{PREFIX}/channels/{family}/preview/current.json"
                pending_key = f"{PREFIX}/channels/{family}/preview/pending.json"
                self.assertEqual(origin.current(state_key)["version"], "1.2.3")
                self.assertEqual(origin.current(pending_key)["state"], "pending")
                self.assertEqual(origin.current(pending_key)["plan"]["operation"], "publish")

                options = {"rehearsal": True, "catalog": self.catalog, "storage_prefix": PREFIX}
                plan = halt_distribution("1.2.3", "1.2.2", channels=("preview",))
                rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                signed = self.work / f"pub-stop-{family}-signed"
                signed.mkdir()
                prepared = repository_withdrawal.resign(
                    rows, ORIGIN, signed, self.private, fetch=origin.fetch, read=origin.read, **options
                )
                repository_withdrawal.apply(
                    prepared, ORIGIN, signed=signed if family == "deb" else None,
                    fetch=origin.fetch, transport=origin, **options
                )

                self.assertEqual(origin.current(state_key)["operation"], "withdraw")
                self.assertEqual(origin.current(state_key)["version"], "1.2.2")
                self.assertEqual(origin.current(pending_key)["state"], "completed")
                self.assertEqual(origin.current(pending_key)["plan"]["operation"], "withdraw")

                r124, d124 = self.assemble(family, "1.2.4", self.work / f"pub-stop-{family}-1.2.4")
                s124 = repository_r2.publish_r2(
                    r124, d124, self.catalog, PREFIX, ORIGIN,
                    origin.current(state_key)["generation"], True, transport=origin
                )
                self.assertEqual(s124["version"], "1.2.4")

        with self.subTest(family="pacman"):
            origin = RehearsalOrigin()
            pac_catalog = pacman_repository_fixtures.trust(self.work / "pub-stop-pacman-trust")
            r1, d1 = pacman_repository_fixtures.generation("pacman-0.0.1-x86_64", self.work / "pub-stop-pac-1")
            s1 = pacman_r2.publish_r2(r1, d1, pac_catalog, PREFIX, ORIGIN, None, True, transport=origin)
            r2, d2 = pacman_repository_fixtures.generation("pacman-0.0.2-x86_64", self.work / "pub-stop-pac-2")
            origin.fail_readback = "/current.json"
            with self.assertRaises(OSError):
                pacman_r2.publish_r2(
                    r2, d2, pac_catalog, PREFIX, ORIGIN, s1["generation"], True, transport=origin
                )
            origin.fail_readback = None

            state_key = f"{PREFIX}/channels/pacman/preview/x86_64/current.json"
            pending_key = f"{PREFIX}/channels/pacman/preview/x86_64/pending.json"
            self.assertEqual(origin.current(state_key)["version"], "0.0.2")
            self.assertEqual(origin.current(pending_key)["state"], "pending")
            self.assertEqual(origin.current(pending_key)["plan"]["operation"], "publish")

            options = {"rehearsal": True, "catalog": pac_catalog, "storage_prefix": PREFIX}
            plan = halt_distribution("0.0.2", "0.0.1", channels=("preview",))
            rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
            signed = self.work / "pub-stop-pac-signed"
            signed.mkdir()
            prepared = repository_withdrawal.resign(
                rows, ORIGIN, signed, self.private, fetch=origin.fetch, read=origin.read, **options
            )
            repository_withdrawal.apply(prepared, ORIGIN, fetch=origin.fetch, transport=origin, **options)

            self.assertEqual(origin.current(state_key)["operation"], "withdraw")
            self.assertEqual(origin.current(state_key)["version"], "0.0.1")
            self.assertEqual(origin.current(pending_key)["state"], "completed")
            self.assertEqual(origin.current(pending_key)["plan"]["operation"], "withdraw")

    def test_halt_refuses_foreign_pending_release_before_current_upload_and_names_version(self):
        origin = RehearsalOrigin()
        published = {}
        for version in ("1.2.2", "1.2.3"):
            receipt, directory = self.assemble("deb", version, self.work / f"foreign-pub-{version}")
            expected = published["1.2.2"]["generation"] if published else None
            published[version] = repository_r2.publish_r2(
                receipt, directory, self.catalog, PREFIX, ORIGIN, expected, True, transport=origin
            )
        r124, d124 = self.assemble("deb", "1.2.4", self.work / "foreign-pub-1.2.4")
        origin.fail_before_put = "/current.json"
        with self.assertRaises(OSError):
            repository_r2.publish_r2(
                r124, d124, self.catalog, PREFIX, ORIGIN, published["1.2.3"]["generation"], True, transport=origin
            )
        origin.fail_before_put = None
        before = dict(origin.objects)
        options = {"rehearsal": True, "catalog": self.catalog, "storage_prefix": PREFIX}
        plan = halt_distribution("1.2.3", "1.2.2", channels=("preview",))
        with self.assertRaisesRegex(ValueError, r"1\.2\.4.*requires exact operation recovery"):
            repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
        self.assertEqual(origin.objects, before)

    def _public_index_offers_version(self, family: str, origin: RehearsalOrigin, restored_gen: str, halted_gen: str):
        if family == "deb":
            release_bytes = origin.objects[f"{PREFIX}/channels/deb/preview/dists/preview/Release"]
            inrelease_bytes = origin.objects[f"{PREFIX}/channels/deb/preview/dists/preview/InRelease"]
            packages_bytes = origin.objects[f"{PREFIX}/channels/deb/preview/dists/preview/main/binary-amd64/Packages"]
            self.assertEqual(release_bytes, origin.objects[f"{PREFIX}/generations/{restored_gen}/dists/preview/Release"])
            self.assertEqual(inrelease_bytes, origin.objects[f"{PREFIX}/generations/{restored_gen}/dists/preview/InRelease"])
            self.assertEqual(packages_bytes, origin.objects[f"{PREFIX}/generations/{restored_gen}/dists/preview/main/binary-amd64/Packages"])
            self.assertNotEqual(inrelease_bytes, origin.objects[f"{PREFIX}/generations/{halted_gen}/dists/preview/InRelease"])
        elif family == "rpm":
            mirrorlist = origin.objects[f"{PREFIX}/channels/rpm/preview/mirrorlist"].decode()
            self.assertIn(f"/generations/{restored_gen}", mirrorlist)
            self.assertNotIn(f"/generations/{halted_gen}", mirrorlist)
        else:
            repo_name = "painted-wolf-code-preview"
            for suffix in (".db", ".db.tar.gz", ".files", ".files.tar.gz"):
                live = origin.objects[f"{PREFIX}/channels/pacman/preview/x86_64/{repo_name}{suffix}"]
                gen = origin.objects[f"{PREFIX}/generations/{restored_gen}/{repo_name}{suffix}"]
                self.assertEqual(live, gen)

    def test_halt_withdraws_interrupted_publish_after_each_upload_for_apt_rpm_and_pacman(self):
        for family in ("deb", "rpm", "pacman"):
            catalog = self.catalog
            v1, v2 = ("0.0.1", "0.0.2") if family == "pacman" else ("1.2.2", "1.2.3")
            state_key = (f"{PREFIX}/channels/pacman/preview/x86_64/current.json"
                         if family == "pacman" else f"{PREFIX}/channels/{family}/preview/current.json")
            pending_key = state_key.removesuffix("current.json") + "pending.json"

            # Record the exact upload sequence starting from pending.json on a clean publish of v2.
            probe = RehearsalOrigin()
            if family == "pacman":
                _, raw_pac1 = pacman_repository_fixtures.generation(f"pacman-{v1}-x86_64", self.work / f"eu-probe-{family}-1-raw")
                _, raw_pac2 = pacman_repository_fixtures.generation(f"pacman-{v2}-x86_64", self.work / f"eu-probe-{family}-2-raw")
                r1, d1 = self._resign_pacman_fixture(raw_pac1, self.work / f"eu-probe-{family}-1")
                r2, d2 = self._resign_pacman_fixture(raw_pac2, self.work / f"eu-probe-{family}-2")
                s1 = pacman_r2.publish_r2(r1, d1, catalog, PREFIX, ORIGIN, None, True, transport=probe)
            else:
                r1, d1 = self.assemble(family, v1, self.work / f"eu-probe-{family}-1")
                r2, d2 = self.assemble(family, v2, self.work / f"eu-probe-{family}-2")
                if family == "deb":
                    r1_date = native_repositories.release_date((d1 / "dists/preview/Release").read_bytes())
                    r2 = native_repositories.resign(r2, d2, catalog, self.private, True, after=r1_date)
                s1 = repository_r2.publish_r2(r1, d1, catalog, PREFIX, ORIGIN, None, True, transport=probe)

            uploads: list[str] = []
            orig_put = probe.put
            def record_put(key, source, mutable=False):
                uploads.append(key)
                return orig_put(key, source, mutable)
            probe.put = record_put
            if family == "pacman":
                pacman_r2.publish_r2(r2, d2, catalog, PREFIX, ORIGIN, s1["generation"], True, transport=probe)
            else:
                repository_r2.publish_r2(r2, d2, catalog, PREFIX, ORIGIN, s1["generation"], True, transport=probe)

            pending_idx = uploads.index(pending_key)
            # Every upload from pending.json up to (and including) current.json (before final completed marker).
            stop_keys = uploads[pending_idx:-1]
            self.assertGreaterEqual(len(stop_keys), 3)
            self.assertEqual(stop_keys[0], pending_key)
            self.assertEqual(stop_keys[-1], state_key)

            for step_index, stop_key in enumerate(stop_keys):
                with self.subTest(family=family, step=step_index, stop_key=stop_key):
                    origin = RehearsalOrigin()
                    if family == "pacman":
                        p1 = pacman_r2.publish_r2(r1, d1, catalog, PREFIX, ORIGIN, None, True, transport=origin)
                    else:
                        p1 = repository_r2.publish_r2(r1, d1, catalog, PREFIX, ORIGIN, None, True, transport=origin)

                    # Fail immediately after the exact stop_key upload (by count, in case a key appears twice).
                    target_occurrence = stop_keys[: step_index + 1].count(stop_key)
                    seen = 0
                    base_put = origin.put
                    def fail_at_step(key, source, mutable=False):
                        nonlocal seen
                        base_put(key, source, mutable)
                        if key == stop_key:
                            seen += 1
                            if seen == target_occurrence:
                                raise OSError(f"stopped after {key}")
                    origin.put = fail_at_step
                    with self.assertRaises(OSError):
                        if family == "pacman":
                            pacman_r2.publish_r2(r2, d2, catalog, PREFIX, ORIGIN, p1["generation"], True, transport=origin)
                        else:
                            repository_r2.publish_r2(r2, d2, catalog, PREFIX, ORIGIN, p1["generation"], True, transport=origin)
                    origin.put = base_put

                    self.assertEqual(origin.current(pending_key)["state"], "pending")
                    options = {"rehearsal": True, "catalog": catalog, "storage_prefix": PREFIX}
                    plan = halt_distribution(v2, v1, channels=("preview",))
                    rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                    withdraw_rows = [row for row in rows if row["action"] == "withdraw" and row["family"] == family]
                    self.assertEqual(len(withdraw_rows), 1, f"expected withdraw (not keep) after stop at {stop_key}")

                    signed = self.work / f"eu-signed-{family}-{step_index}"
                    signed.mkdir()
                    prepared = repository_withdrawal.resign(
                        rows, ORIGIN, signed, self.private, fetch=origin.fetch, read=origin.read, **options
                    )

                    # Record every upload performed during the halt itself.
                    halt_uploads: list[tuple[str, bytes]] = []
                    real_put = origin.put
                    def record_halt_put(key, source, mutable=False):
                        halt_uploads.append((key, source.read_bytes()))
                        return real_put(key, source, mutable)
                    origin.put = record_halt_put
                    repository_withdrawal.apply(
                        prepared, ORIGIN, signed=signed if family == "deb" else None,
                        fetch=origin.fetch, transport=origin, **options
                    )
                    origin.put = real_put

                    # Determine whether stop_key was strictly before the halted generation became public.
                    halted_gen = identity(r2)
                    if family == "deb":
                        public_trigger = f"{PREFIX}/channels/deb/preview/dists/preview/InRelease"
                    elif family == "rpm":
                        public_trigger = f"{PREFIX}/channels/rpm/preview/mirrorlist"
                    else:
                        public_trigger = f"{PREFIX}/channels/pacman/preview/x86_64/painted-wolf-code-preview.db"
                    was_public = step_index >= stop_keys.index(public_trigger)
                    if not was_public:
                        # No upload under channels/ may carry the halted generation.
                        for up_key, up_bytes in halt_uploads:
                            if f"{PREFIX}/channels/" in up_key:
                                self.assertNotIn(halted_gen.encode(), up_bytes,
                                                 f"halt uploaded halted generation {halted_gen} to {up_key}")
                                if family == "deb" and up_key.endswith(("/InRelease", "/Release", "/Release.gpg")):
                                    rel = up_key.split("/channels/deb/preview/", 1)[1]
                                    self.assertNotEqual(up_bytes, origin.objects[f"{PREFIX}/generations/{halted_gen}/{rel}"],
                                                        f"halt uploaded halted apt index {up_key}")
                                elif family == "pacman" and not up_key.endswith(("/current.json", "/pending.json")):
                                    rel = up_key.rsplit("/", 1)[1]
                                    self.assertNotEqual(up_bytes, origin.objects[f"{PREFIX}/generations/{halted_gen}/{rel}"],
                                                        f"halt uploaded halted pacman file {up_key}")

                    active = origin.current(state_key)
                    if was_public:
                        self.assertEqual(active["operation"], "withdraw")
                        self.assertEqual(origin.current(pending_key)["plan"]["operation"], "withdraw")
                    else:
                        self.assertEqual(active["generation"], p1["generation"])
                    self.assertEqual(active["version"], v1)
                    self.assertEqual(origin.current(pending_key)["state"], "completed")
                    self.assertIn(f"{PREFIX}/withdrawn/{halted_gen}.json", origin.objects)
                    self._public_index_offers_version(family, origin, active["generation"], halted_gen)

                    after_rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                    self.assertTrue(all(row["action"] == "keep" for row in after_rows))

                    # Verify the next higher version can still be published after the halt.
                    if family in ("deb", "rpm"):
                        r_next, d_next = self.assemble(family, "1.2.4", self.work / f"eu-next-{family}-{step_index}")
                        s_next = repository_r2.publish_r2(
                            r_next, d_next, catalog, PREFIX, ORIGIN, active["generation"], True, transport=origin
                        )
                        self.assertEqual(s_next["version"], "1.2.4")
                    else:
                        r_next, d_next = self._resign_pacman_fixture(
                            d2,
                            self.work / f"eu-next-pacman-{step_index}",
                            version="0.0.3",
                            keep_package_sig=True,
                            gzip_mtime=1700000000 + step_index + 1,
                        )
                        next_db = next(d_next.rglob("*.db")).read_bytes()
                        halted_db = next(d2.rglob("*.db")).read_bytes()
                        self.assertNotEqual(next_db, halted_db, "next pacman fixture must have distinct signed .db bytes")
                        s_next = pacman_r2.publish_r2(
                            r_next, d_next, catalog, PREFIX, ORIGIN, active["generation"], True, transport=origin
                        )
                        self.assertEqual(s_next["version"], "0.0.3")

    def test_halt_withdraws_after_same_version_republish_stops(self):
        pac_catalog = pacman_repository_fixtures.trust(self.work / "repub-pac-trust")
        for family in ("deb", "rpm", "pacman"):
            catalog = pac_catalog if family == "pacman" else self.catalog
            v1, v2 = ("0.0.1", "0.0.2") if family == "pacman" else ("1.2.2", "1.2.3")
            state_key = (f"{PREFIX}/channels/pacman/preview/x86_64/current.json"
                         if family == "pacman" else f"{PREFIX}/channels/{family}/preview/current.json")
            pending_key = state_key.removesuffix("current.json") + "pending.json"
            with self.subTest(family=family):
                origin = RehearsalOrigin()
                if family == "pacman":
                    r1, d1 = pacman_repository_fixtures.generation(f"pacman-{v1}-x86_64", self.work / f"repub-{family}-1")
                    r2, d2 = pacman_repository_fixtures.generation(f"pacman-{v2}-x86_64", self.work / f"repub-{family}-2")
                    s1 = pacman_r2.publish_r2(r1, d1, catalog, PREFIX, ORIGIN, None, True, transport=origin)
                    s2 = pacman_r2.publish_r2(r2, d2, catalog, PREFIX, ORIGIN, s1["generation"], True, transport=origin)
                else:
                    r1, d1 = self.assemble(family, v1, self.work / f"repub-{family}-1")
                    r2, d2 = self.assemble(family, v2, self.work / f"repub-{family}-2")
                    s1 = repository_r2.publish_r2(r1, d1, catalog, PREFIX, ORIGIN, None, True, transport=origin)
                    s2 = repository_r2.publish_r2(r2, d2, catalog, PREFIX, ORIGIN, s1["generation"], True, transport=origin)

                # Publish the same version again with expected=s2["generation"] and stop before completed.
                origin.fail_before_put = "/current.json"
                with self.assertRaises(OSError):
                    if family == "pacman":
                        pacman_r2.publish_r2(r2, d2, catalog, PREFIX, ORIGIN, s2["generation"], True, transport=origin)
                    else:
                        repository_r2.publish_r2(r2, d2, catalog, PREFIX, ORIGIN, s2["generation"], True, transport=origin)
                origin.fail_before_put = None
                self.assertEqual(origin.current(pending_key)["state"], "pending")
                self.assertEqual(origin.current(pending_key)["plan"]["expected"], s2["generation"])

                options = {"rehearsal": True, "catalog": catalog, "storage_prefix": PREFIX}
                plan = halt_distribution(v2, v1, channels=("preview",))
                rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                withdraw_rows = [row for row in rows if row["action"] == "withdraw" and row["family"] == family]
                self.assertEqual(len(withdraw_rows), 1)
                signed = self.work / f"repub-signed-{family}"
                signed.mkdir()
                prepared = repository_withdrawal.resign(
                    rows, ORIGIN, signed, self.private, fetch=origin.fetch, read=origin.read, **options
                )
                repository_withdrawal.apply(
                    prepared, ORIGIN, signed=signed if family == "deb" else None,
                    fetch=origin.fetch, transport=origin, **options
                )
                active = origin.current(state_key)
                self.assertEqual(active["operation"], "withdraw")
                self.assertEqual(active["version"], v1)
                self.assertEqual(origin.current(pending_key)["state"], "completed")
                self._public_index_offers_version(family, origin, active["generation"], s2["generation"])

    def test_halt_refuses_unretained_pending_mark_instead_of_answering_keep(self):
        origin = RehearsalOrigin()
        r1, d1 = self.assemble("deb", "1.2.2", self.work / "unretained-deb-1.2.2")
        s1 = repository_r2.publish_r2(r1, d1, self.catalog, PREFIX, ORIGIN, None, True, transport=origin)
        pending_key = f"{PREFIX}/channels/deb/preview/pending.json"
        origin.objects[pending_key] = encoded({
            "format_version": 1,
            "state": "pending",
            "plan": {
                "format_version": 1,
                "generation": "e" * 64,
                "activation_sha256": "d" * 64,
                "expected": s1["generation"],
                "operation": "publish",
                "storage_prefix": PREFIX,
                "base_url": ORIGIN,
                "phase": "activate",
            },
        })
        options = {"rehearsal": True, "catalog": self.catalog, "storage_prefix": PREFIX}
        plan = halt_distribution("1.2.3", "1.2.2", channels=("preview",))
        with self.assertRaisesRegex(ValueError, "retained generation|pending activation"):
            repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)

    def _resign_pacman_fixture(
        self,
        source_dir: Path,
        dest_dir: Path,
        *,
        version: str | None = None,
        keep_package_sig: bool = False,
        gzip_mtime: int | None = None,
    ) -> tuple[dict, Path]:
        import base64
        import gzip
        import io
        import tarfile
        from scripts.linux_release.openpgp import selection
        from scripts.linux_release.signing import digest as file_digest
        from scripts.linux_release.repository_objects import encoded as canonical_encoded

        shutil.copytree(source_dir, dest_dir)
        receipt = json.loads((dest_dir / "generation.json").read_text())
        if version is not None:
            receipt["version"] = version
        signer, _ = selection(self.catalog, True)
        repo = receipt["repository"]

        pkg_name = receipt["packages"][0]["file"]
        pkg_path = dest_dir / pkg_name
        pkg_sig_path = dest_dir / (pkg_name + ".sig")
        if not keep_package_sig:
            pacman_repository.binary_signature(pkg_path, pkg_sig_path, self.catalog, self.private, True)
        new_pgpsig = base64.b64encode(pkg_sig_path.read_bytes()).decode("ascii")

        for suffix in ("db", "files"):
            archive_path = dest_dir / f"{repo}.{suffix}.tar.gz"
            buf = io.BytesIO()
            gz_kwargs = {"filename": "", "mode": "wb", "fileobj": buf}
            if gzip_mtime is not None:
                gz_kwargs["mtime"] = gzip_mtime
            with tarfile.open(archive_path, "r:gz") as zin, \
                 gzip.GzipFile(**gz_kwargs) as gzout, \
                 tarfile.open(fileobj=gzout, mode="w") as zout:
                for member in zin.getmembers():
                    data = zin.extractfile(member).read() if member.isfile() else None
                    if data is not None and member.name.endswith("/desc"):
                        lines = data.decode("utf-8").splitlines()
                        for i, line in enumerate(lines):
                            if line == "%PGPSIG%" and i + 1 < len(lines):
                                lines[i + 1] = new_pgpsig
                        data = ("\n".join(lines) + "\n").encode("utf-8")
                        member.size = len(data)
                    zout.addfile(member, io.BytesIO(data) if data is not None else None)
            archive_bytes = buf.getvalue()
            archive_path.write_bytes(archive_bytes)
            (dest_dir / f"{repo}.{suffix}").write_bytes(archive_bytes)
            sig_path = dest_dir / f"{repo}.{suffix}.tar.gz.sig"
            pacman_repository.binary_signature(archive_path, sig_path, self.catalog, self.private, True)
            (dest_dir / f"{repo}.{suffix}.sig").write_bytes(sig_path.read_bytes())

        receipt["signing_generation"] = signer["generation"]
        receipt["key_fingerprint"] = signer["fingerprint"]
        for obj in receipt["objects"]:
            p = dest_dir / obj["path"]
            obj["sha256"] = file_digest(p)
            obj["size"] = p.stat().st_size
        receipt["inventory_sha256"] = pacman_repository.hashlib.sha256(
            json.dumps(receipt["objects"], sort_keys=True, separators=(",", ":")).encode()
        ).hexdigest()
        (dest_dir / "generation.json").write_bytes(canonical_encoded(receipt))
        return receipt, dest_dir

    def test_halt_after_interrupted_repository_recovery_or_rotation(self):
        old_catalog = native_repository_fixtures.trust(self.work / "previous-trust")
        old, old_dir = native_repository_fixtures.generation("rpm-0.0.1", self.work)
        trust = json.loads(self.catalog.read_bytes())
        trust["signing_generation"] = trust["generations"][0]["generation"] = 2
        catalog = self.work / "rotated.json"
        shutil.copyfile(self.catalog.parent / trust["generations"][0]["public_key"],
                        self.work / trust["generations"][0]["public_key"])
        catalog.write_bytes(encoded(trust))
        offer_dir, empty_dir = self.work / "offer", self.work / "empty"
        selected = manifest("rpm", self.inputs, version="1.2.3")
        offer = native_repositories.assemble("rpm", selected, self.inputs, offer_dir, "preview",
                                             catalog, self.private, rehearsal=True, package=PACKAGE)
        empty = native_repositories.assemble("rpm", {**selected, "packages": []}, self.inputs,
                                             empty_dir, "preview", catalog, self.private,
                                             rehearsal=True, architectures=["amd64"])
        plan = halt_distribution("1.2.3", None, channels=("preview",))
        state_key = f"{PREFIX}/channels/rpm/preview/current.json"
        pending_key = f"{PREFIX}/channels/rpm/preview/pending.json"
        for operation in ("recover", "rotate"):
            with self.subTest(operation=operation):
                origin = RehearsalOrigin()
                options = dict(rehearsal=True, catalog=catalog, storage_prefix=PREFIX, transport=origin)
                repository_r2.publish_r2(old, old_dir, old_catalog, PREFIX, ORIGIN, None, True, transport=origin)
                release_repositories.retain_withdrawal(empty, offer, empty_dir, ORIGIN, lambda _: None, **options)
                if operation == "recover":
                    release_repositories.retain_generation(offer, offer_dir, ORIGIN, catalog, PREFIX, True,
                                                           origin.put, origin.public_bytes)
                origin.fail_after_put = state_key
                with self.assertRaises(OSError):
                    repository_r2.publish_r2(offer, offer_dir, catalog, PREFIX, ORIGIN, identity(old),
                                              True, operation, transport=origin)
                origin.fail_after_put = None
                active, pending = origin.current(state_key), origin.current(pending_key)
                self.assertEqual((active["operation"], active["generation"]), (operation, identity(offer)))
                self.assertEqual((pending["state"], pending["plan"]["operation"]), ("pending", operation))
                for field, value in (("operation", "publish"), ("activation_sha256", "0" * 64)):
                    with self.subTest(foreign=field):
                        origin.objects[pending_key] = encoded({**pending, "plan": {**pending["plan"], field: value}})
                        before = dict(origin.objects)
                        with self.assertRaises(ValueError):
                            repository_withdrawal.prepare(plan, base_url=ORIGIN, **options)
                        self.assertEqual(origin.objects, before)
                for label, bad_marker in (
                    ("format_version", {**pending, "format_version": 2}),
                    ("extra_field", {**pending, "unexpected": True}),
                ):
                    with self.subTest(malformed_envelope=label):
                        origin.objects[pending_key] = encoded(bad_marker)
                        before = dict(origin.objects)
                        with self.assertRaises(ValueError):
                            repository_withdrawal.prepare(plan, base_url=ORIGIN, **options)
                        self.assertEqual(origin.objects, before)
                origin.objects[pending_key] = encoded(pending)
                rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, **options)
                repository_withdrawal.apply(rows, ORIGIN, fetch=origin.fetch, **options)
                self.assertEqual(origin.current(state_key)["generation"], identity(empty))
                self.assertEqual(origin.current(pending_key)["state"], "completed")
                self.assertEqual(origin.current(pending_key)["plan"]["operation"], "withdraw")
                self._public_index_offers_version("rpm", origin, identity(empty), identity(offer))

    def test_halt_refuses_corrupt_pending_marker_on_pre_current_abort_and_rereads_before_writes(self):
        old_dir, offer_dir = self.work / "abort-old", self.work / "abort-offer"
        old = native_repositories.assemble("rpm", manifest("rpm", self.inputs, version="1.2.2"),
                                           self.inputs, old_dir, "preview", self.catalog, self.private,
                                           rehearsal=True, package=PACKAGE)
        offer = native_repositories.assemble("rpm", manifest("rpm", self.inputs, version="1.2.3"),
                                             self.inputs, offer_dir, "preview", self.catalog, self.private,
                                             rehearsal=True, package=PACKAGE)
        plan = halt_distribution("1.2.3", None, channels=("preview",))
        pending_key = f"{PREFIX}/channels/rpm/preview/pending.json"
        origin = RehearsalOrigin()
        options = dict(rehearsal=True, catalog=self.catalog, storage_prefix=PREFIX, transport=origin)
        repository_r2.publish_r2(old, old_dir, self.catalog, PREFIX, ORIGIN, None, True, transport=origin)
        origin.fail_after_put = pending_key
        with self.assertRaises(OSError):
            repository_r2.publish_r2(offer, offer_dir, self.catalog, PREFIX, ORIGIN, identity(old),
                                      True, transport=origin)
        origin.fail_after_put = None
        pending = origin.current(pending_key)
        self.assertEqual(pending["state"], "pending")

        # Corrupt activation_sha256 or outer envelope must refuse in prepare with zero writes.
        for label, bad_marker in (
            ("activation_sha256", {**pending, "plan": {**pending["plan"], "activation_sha256": "0" * 64}}),
            ("format_version", {**pending, "format_version": 2}),
            ("extra_field", {**pending, "extra": 1}),
        ):
            with self.subTest(pre_current_corrupt=label):
                origin.objects[pending_key] = encoded(bad_marker)
                before = dict(origin.objects)
                with self.assertRaises(ValueError):
                    repository_withdrawal.prepare(plan, base_url=ORIGIN, **options)
                self.assertEqual(origin.objects, before)

        # Valid prepare followed by pending drift before apply must refuse before writing tombstones.
        origin.objects[pending_key] = encoded(pending)
        rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, **options)
        origin.objects[pending_key] = encoded({**pending, "plan": {**pending["plan"], "activation_sha256": "f" * 64}})
        before_apply = dict(origin.objects)
        with self.assertRaises(ValueError):
            repository_withdrawal.apply(rows, ORIGIN, fetch=origin.fetch, **options)
        self.assertEqual(origin.objects, before_apply)

    def test_halt_abort_refuses_disappeared_pending_changed_active_before_writes_and_names_damaged_record(self):
        old_dir, offer_dir, newer_dir = self.work / "ab2-old", self.work / "ab2-offer", self.work / "ab2-newer"
        old = native_repositories.assemble("rpm", manifest("rpm", self.inputs, version="1.2.2"),
                                           self.inputs, old_dir, "preview", self.catalog, self.private,
                                           rehearsal=True, package=PACKAGE)
        offer = native_repositories.assemble("rpm", manifest("rpm", self.inputs, version="1.2.3"),
                                             self.inputs, offer_dir, "preview", self.catalog, self.private,
                                             rehearsal=True, package=PACKAGE)
        newer = native_repositories.assemble("rpm", manifest("rpm", self.inputs, version="1.2.4"),
                                             self.inputs, newer_dir, "preview", self.catalog, self.private,
                                             rehearsal=True, package=PACKAGE)
        plan = halt_distribution("1.2.3", None, channels=("preview",))
        state_key = f"{PREFIX}/channels/rpm/preview/current.json"
        pending_key = f"{PREFIX}/channels/rpm/preview/pending.json"
        origin = RehearsalOrigin()
        options = dict(rehearsal=True, catalog=self.catalog, storage_prefix=PREFIX, transport=origin)
        repository_r2.publish_r2(old, old_dir, self.catalog, PREFIX, ORIGIN, None, True, transport=origin)
        origin.fail_after_put = pending_key
        with self.assertRaises(OSError):
            repository_r2.publish_r2(offer, offer_dir, self.catalog, PREFIX, ORIGIN, identity(old),
                                      True, transport=origin)
        origin.fail_after_put = None
        pending = origin.current(pending_key)
        self.assertEqual(pending["state"], "pending")

        # 1. Damaged pending record (wrong shape, non-JSON, non-object) stops the halt naming the record
        # without advising removal; foreign origin/prefix is not called damaged.
        for label, raw_bytes in (
            ("wrong_format_version", encoded({**pending, "format_version": 2})),
            ("non_json", b"{not-json"),
            ("non_object", b"[]\n"),
        ):
            with self.subTest(damaged=label):
                origin.objects[pending_key] = raw_bytes
                before_damaged = dict(origin.objects)
                with self.assertRaises(ValueError) as damaged_exc:
                    repository_withdrawal.prepare(plan, base_url=ORIGIN, **options)
                self.assertEqual(origin.objects, before_damaged)
                msg = str(damaged_exc.exception)
                self.assertIn(pending_key, msg)
                self.assertIn("damaged", msg.lower())
                self.assertNotIn("remove", msg.lower())

        for label, foreign_field in (
            ("other_prefix", {"storage_prefix": "other/prefix"}),
            ("other_base_url", {"base_url": "https://other.example.invalid"}),
        ):
            with self.subTest(foreign=label):
                origin.objects[pending_key] = encoded({**pending, "plan": {**pending["plan"], **foreign_field}})
                before_foreign = dict(origin.objects)
                with self.assertRaises(ValueError) as foreign_exc:
                    repository_withdrawal.prepare(plan, base_url=ORIGIN, **options)
                self.assertEqual(origin.objects, before_foreign)
                msg = str(foreign_exc.exception)
                self.assertIn(pending_key, msg)
                self.assertNotIn("damaged", msg.lower())
                self.assertNotIn("remove", msg.lower())

        # Restore valid pending and prepare abort rows.
        origin.objects[pending_key] = encoded(pending)
        rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, **options)
        saved_state = origin.objects[state_key]

        # 2. Disappeared pending record between prepare and apply must refuse with "prepare again" and zero writes.
        del origin.objects[pending_key]
        before_missing = dict(origin.objects)
        with self.assertRaises(ValueError) as missing_exc:
            repository_withdrawal.apply(rows, ORIGIN, fetch=origin.fetch, **options)
        self.assertEqual(origin.objects, before_missing)
        self.assertIn(pending_key, str(missing_exc.exception))
        self.assertIn("prepare again", str(missing_exc.exception))
        self.assertNotIn("needs a retry", str(missing_exc.exception))

        # 3. Active state changed between prepare and apply must refuse with "prepare again" and zero writes.
        origin.objects[pending_key] = encoded(pending)
        newer_active = {
            **origin.current(state_key),
            "generation": identity(newer),
            "version": "1.2.4",
            "previous": identity(old),
        }
        origin.objects[state_key] = encoded(newer_active)
        before_active_drift = dict(origin.objects)
        with self.assertRaises(ValueError) as active_exc:
            repository_withdrawal.apply(rows, ORIGIN, fetch=origin.fetch, **options)
        self.assertEqual(origin.objects, before_active_drift)
        self.assertIn(state_key, str(active_exc.exception))
        self.assertIn("prepare again", str(active_exc.exception))
        self.assertNotIn("needs a retry", str(active_exc.exception))
        origin.objects[state_key] = saved_state

    def test_halt_abort_rechecks_after_download_reports_per_family_steps_and_resumes_first_release_after_markers(self):
        # 1. State changes during download (for both deb and rpm) -> refused before first write.
        for family in ("deb", "rpm"):
            with self.subTest(download_drift_family=family):
                old_dir = self.work / f"dl-old-{family}"
                offer_dir = self.work / f"dl-offer-{family}"
                old = native_repositories.assemble(family, manifest(family, self.inputs, version="1.2.2"),
                                                   self.inputs, old_dir, "preview", self.catalog, self.private,
                                                   rehearsal=True, package=PACKAGE)
                offer = native_repositories.assemble(family, manifest(family, self.inputs, version="1.2.3"),
                                                     self.inputs, offer_dir, "preview", self.catalog, self.private,
                                                     rehearsal=True, package=PACKAGE)
                plan = halt_distribution("1.2.3", None, channels=("preview",))
                pending_key = f"{PREFIX}/channels/{family}/preview/pending.json"
                origin = RehearsalOrigin()
                options = dict(rehearsal=True, catalog=self.catalog, storage_prefix=PREFIX, transport=origin)
                repository_r2.publish_r2(old, old_dir, self.catalog, PREFIX, ORIGIN, None, True, transport=origin)
                origin.fail_after_put = pending_key
                with self.assertRaises(OSError):
                    repository_r2.publish_r2(offer, offer_dir, self.catalog, PREFIX, ORIGIN, identity(old),
                                              True, transport=origin)
                origin.fail_after_put = None
                rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, **options)

                mutated = {"done": False}
                def drifting_fetch(base_url, row, directory):
                    origin.fetch(base_url, row, directory)
                    if not mutated["done"]:
                        mutated["done"] = True
                        del origin.objects[pending_key]

                with self.assertRaises(ValueError) as exc:
                    repository_withdrawal.apply(rows, ORIGIN, fetch=drifting_fetch, **options)
                self.assertIn("prepare again", str(exc.exception))
                self.assertNotIn(f"{PREFIX}/withdrawn/{identity(offer)}.json", origin.objects)

        # 2. Two families (deb + rpm): one stale, one healthy -> healthy one is stopped;
        # when one is stale and one has an upload failure, error names both steps.
        deb_old_dir, deb_offer_dir = self.work / "two-deb-old", self.work / "two-deb-offer"
        rpm_old_dir, rpm_offer_dir = self.work / "two-rpm-old", self.work / "two-rpm-offer"
        deb_old = native_repositories.assemble("deb", manifest("deb", self.inputs, version="1.2.2"),
                                               self.inputs, deb_old_dir, "preview", self.catalog, self.private,
                                               rehearsal=True, package=PACKAGE)
        deb_offer = native_repositories.assemble("deb", manifest("deb", self.inputs, version="1.2.3"),
                                                 self.inputs, deb_offer_dir, "preview", self.catalog, self.private,
                                                 rehearsal=True, package=PACKAGE)
        rpm_old = native_repositories.assemble("rpm", manifest("rpm", self.inputs, version="1.2.2"),
                                               self.inputs, rpm_old_dir, "preview", self.catalog, self.private,
                                               rehearsal=True, package=PACKAGE)
        rpm_offer = native_repositories.assemble("rpm", manifest("rpm", self.inputs, version="1.2.3"),
                                                 self.inputs, rpm_offer_dir, "preview", self.catalog, self.private,
                                                 rehearsal=True, package=PACKAGE)
        plan = halt_distribution("1.2.3", None, channels=("preview",))
        deb_pending_key = f"{PREFIX}/channels/deb/preview/pending.json"
        rpm_pending_key = f"{PREFIX}/channels/rpm/preview/pending.json"
        origin = RehearsalOrigin()
        options = dict(rehearsal=True, catalog=self.catalog, storage_prefix=PREFIX, transport=origin)
        for fam, old_rec, old_d, offer_rec, offer_d, p_key in (
            ("deb", deb_old, deb_old_dir, deb_offer, deb_offer_dir, deb_pending_key),
            ("rpm", rpm_old, rpm_old_dir, rpm_offer, rpm_offer_dir, rpm_pending_key),
        ):
            repository_r2.publish_r2(old_rec, old_d, self.catalog, PREFIX, ORIGIN, None, True, transport=origin)
            origin.fail_after_put = p_key
            with self.assertRaises(OSError):
                repository_r2.publish_r2(offer_rec, offer_d, self.catalog, PREFIX, ORIGIN, identity(old_rec),
                                          True, transport=origin)
            origin.fail_after_put = None
        rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, **options)
        saved_origin = dict(origin.objects)

        # Case 2a: rpm stale (pending gone), deb healthy -> deb is stopped, error says prepare again for rpm.
        del origin.objects[rpm_pending_key]
        with self.assertRaises(ValueError) as one_stale_exc:
            repository_withdrawal.apply(rows, ORIGIN, fetch=origin.fetch, **options)
        self.assertEqual(origin.current(deb_pending_key)["state"], "completed")
        self.assertIn(f"{PREFIX}/withdrawn/{identity(deb_offer)}.json", origin.objects)
        self.assertNotIn(f"{PREFIX}/withdrawn/{identity(rpm_offer)}.json", origin.objects)
        self.assertIn("prepare again", str(one_stale_exc.exception))
        self.assertIn("rpm preview", str(one_stale_exc.exception))
        self.assertNotIn("needs a retry", str(one_stale_exc.exception))

        # Case 2b: rpm stale + deb upload error -> error names both steps with their families.
        origin.objects = dict(saved_origin)
        del origin.objects[rpm_pending_key]
        origin.fail_before_put = f"{PREFIX}/withdrawn/{identity(deb_offer)}.json"
        with self.assertRaises(ValueError) as both_exc:
            repository_withdrawal.apply(rows, ORIGIN, fetch=origin.fetch, **options)
        origin.fail_before_put = None
        msg = str(both_exc.exception)
        self.assertIn("prepare again", msg)
        self.assertIn("retry", msg)
        self.assertIn("rpm preview", msg)
        self.assertIn("deb preview", msg)

        # 3. F3: first-release abort breaks off after writing withdrawal markers,
        # then prepare + apply again finish in the stopped state.
        for family in ("deb", "rpm"):
            with self.subTest(first_release_f3=family):
                f3_origin = RehearsalOrigin()
                f3_options = dict(rehearsal=True, catalog=self.catalog, storage_prefix=PREFIX, transport=f3_origin)
                offer_dir = self.work / f"f3-offer-{family}"
                empty_dir = self.work / f"f3-empty-{family}"
                offer = native_repositories.assemble(family, manifest(family, self.inputs, version="1.2.3"),
                                                     self.inputs, offer_dir, "preview", self.catalog, self.private,
                                                     rehearsal=True, package=PACKAGE)
                empty = native_repositories.assemble(
                    family,
                    {"format_version": 1, "source_commit": offer["source_commit"], "version": "1.2.3", "packages": []},
                    self.inputs, empty_dir, "preview", self.catalog, self.private,
                    rehearsal=True, architectures=["amd64"],
                )
                release_repositories.retain_withdrawal(
                    empty, offer, empty_dir, ORIGIN, lambda _s: None, **f3_options
                )
                state_key = f"{PREFIX}/channels/{family}/preview/current.json"
                pending_key = f"{PREFIX}/channels/{family}/preview/pending.json"
                ver_marker_key = f"{PREFIX}/withdrawn-versions/{family}/preview/all/1.2.3.json"
                f3_origin.fail_after_put = pending_key
                with self.assertRaises(OSError):
                    repository_r2.publish_r2(offer, offer_dir, self.catalog, PREFIX, ORIGIN, None, True, transport=f3_origin)
                f3_origin.fail_after_put = None
                self.assertIsNone(f3_origin.current(state_key))

                rows1 = repository_withdrawal.prepare(plan, base_url=ORIGIN, **f3_options)
                f3_origin.fail_after_put = ver_marker_key
                with self.assertRaises(ValueError):
                    repository_withdrawal.apply(rows1, ORIGIN, fetch=f3_origin.fetch, **f3_options)
                f3_origin.fail_after_put = None
                self.assertIn(f"{PREFIX}/withdrawn/{identity(offer)}.json", f3_origin.objects)
                self.assertIn(ver_marker_key, f3_origin.objects)
                self.assertIsNone(f3_origin.current(state_key))

                rows2 = repository_withdrawal.prepare(plan, base_url=ORIGIN, **f3_options)
                repository_withdrawal.apply(rows2, ORIGIN, fetch=f3_origin.fetch, **f3_options)
                self.assertEqual(f3_origin.current(state_key)["generation"], identity(empty))
                self.assertEqual(f3_origin.current(state_key)["packages"], [])
                self.assertEqual(f3_origin.current(pending_key)["state"], "completed")
                self._public_index_offers_version(family, f3_origin, identity(empty), identity(offer))

    def test_halt_storage_read_error_reports_retry_with_key_and_not_damaged(self):
        old_dir, offer_dir = self.work / "serr-old", self.work / "serr-offer"
        old = native_repositories.assemble("rpm", manifest("rpm", self.inputs, version="1.2.2"),
                                           self.inputs, old_dir, "preview", self.catalog, self.private,
                                           rehearsal=True, package=PACKAGE)
        offer = native_repositories.assemble("rpm", manifest("rpm", self.inputs, version="1.2.3"),
                                             self.inputs, offer_dir, "preview", self.catalog, self.private,
                                             rehearsal=True, package=PACKAGE)
        plan = halt_distribution("1.2.3", None, channels=("preview",))
        pending_key = f"{PREFIX}/channels/rpm/preview/pending.json"
        origin = RehearsalOrigin()
        options = dict(rehearsal=True, catalog=self.catalog, storage_prefix=PREFIX, transport=origin)
        repository_r2.publish_r2(old, old_dir, self.catalog, PREFIX, ORIGIN, None, True, transport=origin)
        origin.fail_after_put = pending_key
        with self.assertRaises(OSError):
            repository_r2.publish_r2(offer, offer_dir, self.catalog, PREFIX, ORIGIN, identity(old),
                                      True, transport=origin)
        origin.fail_after_put = None
        rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, **options)

        real_current = origin.current
        def failing_pending_read(key, directory):
            if key == pending_key:
                raise ValueError("cannot establish authenticated repository activation state")
            return real_current(key, directory)

        with patch.object(origin, "current", side_effect=failing_pending_read):
            before_prep = dict(origin.objects)
            with self.assertRaises(ValueError) as prep_exc:
                repository_withdrawal.prepare(plan, base_url=ORIGIN, **options)
            self.assertEqual(origin.objects, before_prep)
            prep_msg = str(prep_exc.exception)
            self.assertIn(pending_key, prep_msg)
            self.assertIn("retry", prep_msg.lower())
            self.assertNotIn("damaged", prep_msg.lower())

            before_apply = dict(origin.objects)
            with self.assertRaises(ValueError) as apply_exc:
                repository_withdrawal.apply(rows, ORIGIN, fetch=origin.fetch, **options)
            self.assertEqual(origin.objects, before_apply)
            apply_msg = str(apply_exc.exception)
            self.assertIn(pending_key, apply_msg)
            self.assertIn("retry", apply_msg.lower())
            self.assertNotIn("damaged", apply_msg.lower())

    def test_halt_withdraws_first_release_interrupted_publish_for_apt_rpm_and_pacman(self):
        for family in ("deb", "rpm", "pacman"):
            with self.subTest(family=family):
                origin = RehearsalOrigin()
                catalog = self.catalog
                if family == "pacman":
                    version = "0.0.1"
                    _, raw_dir = pacman_repository_fixtures.generation(
                        f"pacman-{version}-x86_64", self.work / "first-interrupted-pac-raw"
                    )
                    offer, offer_dir = self._resign_pacman_fixture(
                        raw_dir, self.work / "first-interrupted-pac-offer"
                    )
                    empty_dir = self.work / "first-interrupted-pac-empty"
                    empty = pacman_repository.assemble(
                        {"format_version": 1, "source_commit": offer["source_commit"], "version": version,
                         "architecture": "x86_64", "packages": []},
                        self.work, empty_dir, "preview", catalog, self.private, True,
                    )
                    state_key = f"{PREFIX}/channels/pacman/preview/x86_64/current.json"
                    ver_marker_key = f"{PREFIX}/withdrawn-versions/pacman/preview/x86_64/{version}.json"
                else:
                    version = "1.2.3"
                    offer, offer_dir = self.assemble(family, version, self.work / f"first-interrupted-{family}-offer")
                    empty_dir = self.work / f"first-interrupted-{family}-empty"
                    empty = native_repositories.assemble(
                        family,
                        {"format_version": 1, "source_commit": offer["source_commit"], "version": version, "packages": []},
                        self.inputs, empty_dir, "preview", catalog, self.private,
                        rehearsal=True, architectures=["amd64"],
                    )
                    state_key = f"{PREFIX}/channels/{family}/preview/current.json"
                    ver_marker_key = f"{PREFIX}/withdrawn-versions/{family}/preview/all/{version}.json"

                pending_key = state_key.removesuffix("current.json") + "pending.json"
                release_repositories.retain_withdrawal(
                    empty, offer, empty_dir, ORIGIN, lambda _s: None,
                    rehearsal=True, catalog=catalog, storage_prefix=PREFIX, transport=origin,
                )

                origin.fail_before_put = "/current.json"
                with self.assertRaises(OSError):
                    if family == "pacman":
                        pacman_r2.publish_r2(offer, offer_dir, catalog, PREFIX, ORIGIN, None, True, transport=origin)
                    else:
                        repository_r2.publish_r2(offer, offer_dir, catalog, PREFIX, ORIGIN, None, True, transport=origin)
                origin.fail_before_put = None

                self.assertIsNone(origin.current(state_key))
                self.assertEqual(origin.current(pending_key)["state"], "pending")
                self.assertIsNone(origin.current(pending_key)["plan"]["expected"])
                self.assertEqual(origin.current(pending_key)["plan"]["generation"], identity(offer))
                self._public_index_offers_version(family, origin, identity(offer), identity(empty))

                options = {"rehearsal": True, "catalog": catalog, "storage_prefix": PREFIX}
                plan = halt_distribution(version, None, channels=("preview",))
                rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                withdraw_rows = [row for row in rows if row["action"] == "withdraw" and row["family"] == family]
                self.assertEqual(len(withdraw_rows), 1)
                self.assertEqual(withdraw_rows[0]["replacement"], identity(empty))
                self.assertFalse(withdraw_rows[0]["resign"])

                repository_withdrawal.apply(rows, ORIGIN, fetch=origin.fetch, transport=origin, **options)

                active = origin.current(state_key)
                self.assertEqual(active["operation"], "withdraw")
                self.assertEqual(active["generation"], identity(empty))
                self.assertEqual(active["packages"], [])
                self._public_index_offers_version(family, origin, identity(empty), identity(offer))
                self.assertEqual(origin.current(pending_key)["state"], "completed")
                self.assertEqual(origin.current(pending_key)["plan"]["operation"], "withdraw")
                self.assertIn(f"{PREFIX}/withdrawn/{identity(offer)}.json", origin.objects)
                self.assertIn(ver_marker_key, origin.objects)

                after_rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                self.assertTrue(all(row["action"] == "keep" for row in after_rows))

    def test_first_release_halt_never_publishes_before_index_and_recovers_after_halt_interruption(self):
        for family in ("deb", "rpm", "pacman"):
            catalog = self.catalog
            if family == "pacman":
                version = "0.0.1"
                _, raw_dir = pacman_repository_fixtures.generation(
                    f"pacman-{version}-x86_64", self.work / "preindex-first-pac-raw"
                )
                offer, offer_dir = self._resign_pacman_fixture(raw_dir, self.work / "preindex-first-pac-offer")
                empty_dir = self.work / "preindex-first-pac-empty"
                empty = pacman_repository.assemble(
                    {"format_version": 1, "source_commit": offer["source_commit"], "version": version,
                     "architecture": "x86_64", "packages": []},
                    self.work, empty_dir, "preview", catalog, self.private, True,
                )
                state_key = f"{PREFIX}/channels/pacman/preview/x86_64/current.json"
                public_trigger = f"{PREFIX}/channels/pacman/preview/x86_64/painted-wolf-code-preview.db"
            else:
                version = "1.2.3"
                offer, offer_dir = self.assemble(family, version, self.work / f"preindex-first-{family}-offer")
                empty_dir = self.work / f"preindex-first-{family}-empty"
                empty = native_repositories.assemble(
                    family,
                    {"format_version": 1, "source_commit": offer["source_commit"], "version": version, "packages": []},
                    self.inputs, empty_dir, "preview", catalog, self.private,
                    rehearsal=True, architectures=["amd64"],
                )
                state_key = f"{PREFIX}/channels/{family}/preview/current.json"
                public_trigger = (f"{PREFIX}/channels/deb/preview/dists/preview/Release.gpg"
                                  if family == "deb" else f"{PREFIX}/channels/rpm/preview/mirrorlist")
            pending_key = state_key.removesuffix("current.json") + "pending.json"
            halted_gen = identity(offer)

            # Discover exact upload sequence from pending.json onward on a fresh channel.
            probe = RehearsalOrigin()
            uploads: list[str] = []
            orig_put = probe.put
            def rec_probe(key, source, mutable=False):
                uploads.append(key)
                return orig_put(key, source, mutable)
            probe.put = rec_probe
            if family == "pacman":
                pacman_r2.publish_r2(offer, offer_dir, catalog, PREFIX, ORIGIN, None, True, transport=probe)
            else:
                repository_r2.publish_r2(offer, offer_dir, catalog, PREFIX, ORIGIN, None, True, transport=probe)
            stop_keys = uploads[uploads.index(pending_key):-1]
            trigger_idx = stop_keys.index(public_trigger)

            for step_index, stop_key in enumerate(stop_keys):
                with self.subTest(phase="first_release_stop", family=family, step=step_index, stop_key=stop_key):
                    origin = RehearsalOrigin()
                    release_repositories.retain_withdrawal(
                        empty, offer, empty_dir, ORIGIN, lambda _s: None,
                        rehearsal=True, catalog=catalog, storage_prefix=PREFIX, transport=origin,
                    )
                    target_occ = stop_keys[: step_index + 1].count(stop_key)
                    seen = 0
                    base_put = origin.put
                    def fail_at(key, source, mutable=False):
                        nonlocal seen
                        base_put(key, source, mutable)
                        if key == stop_key:
                            seen += 1
                            if seen == target_occ:
                                raise OSError(f"stopped after {key}")
                    origin.put = fail_at
                    with self.assertRaises(OSError):
                        if family == "pacman":
                            pacman_r2.publish_r2(offer, offer_dir, catalog, PREFIX, ORIGIN, None, True, transport=origin)
                        else:
                            repository_r2.publish_r2(offer, offer_dir, catalog, PREFIX, ORIGIN, None, True, transport=origin)
                    origin.put = base_put

                    options = {"rehearsal": True, "catalog": catalog, "storage_prefix": PREFIX}
                    plan = halt_distribution(version, None, channels=("preview",))
                    rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)

                    halt_uploads: list[tuple[str, bytes]] = []
                    def rec_halt(key, source, mutable=False):
                        halt_uploads.append((key, source.read_bytes()))
                        return base_put(key, source, mutable)
                    origin.put = rec_halt
                    repository_withdrawal.apply(rows, ORIGIN, fetch=origin.fetch, transport=origin, **options)
                    origin.put = base_put

                    if step_index < trigger_idx:
                        halted_index_bytes = []
                        if family == "deb":
                            for rel in ("dists/preview/InRelease", "dists/preview/Release"):
                                candidate = offer_dir / rel
                                if candidate.is_file():
                                    halted_index_bytes.append(candidate.read_bytes())
                            self.assertTrue(halted_index_bytes, "expected halted deb index bytes")
                        elif family == "pacman":
                            halted_index_bytes.extend(p.read_bytes() for p in offer_dir.rglob("*.db"))
                            self.assertTrue(halted_index_bytes, "expected halted pacman .db bytes")
                        for up_key, up_bytes in halt_uploads:
                            if f"{PREFIX}/channels/" in up_key:
                                self.assertNotIn(halted_gen.encode(), up_bytes,
                                                 f"first-release halt uploaded halted gen to {up_key}")
                                for forbidden in halted_index_bytes:
                                    self.assertNotEqual(up_bytes, forbidden,
                                                        f"first-release halt uploaded halted index bytes to {up_key}")

                    active = origin.current(state_key)
                    self.assertEqual(active["generation"], identity(empty))
                    self.assertEqual(active["packages"], [])
                    self.assertEqual(origin.current(pending_key)["state"], "completed")
                    self.assertIn(f"{PREFIX}/withdrawn/{halted_gen}.json", origin.objects)
                    after_rows = repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)
                    self.assertTrue(all(row["action"] == "keep" for row in after_rows))

            # Interrupt the halt itself after each of its own uploads (pre-index abort) and rerun.
            for mode in ("with_active", "first_release"):
                with self.subTest(phase="halt_self_interrupted", family=family, mode=mode):
                    def setup_origin(tag: str):
                        o = RehearsalOrigin()
                        if mode == "with_active":
                            if family == "pacman":
                                _, raw1 = pacman_repository_fixtures.generation(
                                    "pacman-0.0.1-x86_64", self.work / f"halt-int-{family}-{tag}-1-raw"
                                )
                                r1, d1 = self._resign_pacman_fixture(raw1, self.work / f"halt-int-{family}-{tag}-1")
                                _, raw2 = pacman_repository_fixtures.generation(
                                    "pacman-0.0.2-x86_64", self.work / f"halt-int-{family}-{tag}-2-raw"
                                )
                                r2, d2 = self._resign_pacman_fixture(raw2, self.work / f"halt-int-{family}-{tag}-2")
                                p1 = pacman_r2.publish_r2(r1, d1, catalog, PREFIX, ORIGIN, None, True, transport=o)
                                o.fail_after_put = "/pending.json"
                                with self.assertRaises(OSError):
                                    pacman_r2.publish_r2(r2, d2, catalog, PREFIX, ORIGIN, p1["generation"], True, transport=o)
                                o.fail_after_put = None
                                return o, halt_distribution("0.0.2", "0.0.1", channels=("preview",)), p1["generation"], identity(r2)
                            else:
                                r1, d1 = self.assemble(family, "1.2.2", self.work / f"halt-int-{family}-{tag}-1")
                                r2, d2 = self.assemble(family, "1.2.3", self.work / f"halt-int-{family}-{tag}-2")
                                p1 = repository_r2.publish_r2(r1, d1, catalog, PREFIX, ORIGIN, None, True, transport=o)
                                o.fail_after_put = "/pending.json"
                                with self.assertRaises(OSError):
                                    repository_r2.publish_r2(r2, d2, catalog, PREFIX, ORIGIN, p1["generation"], True, transport=o)
                                o.fail_after_put = None
                                return o, halt_distribution("1.2.3", "1.2.2", channels=("preview",)), p1["generation"], identity(r2)
                        else:
                            release_repositories.retain_withdrawal(
                                empty, offer, empty_dir, ORIGIN, lambda _s: None,
                                rehearsal=True, catalog=catalog, storage_prefix=PREFIX, transport=o,
                            )
                            o.fail_after_put = "/pending.json"
                            with self.assertRaises(OSError):
                                if family == "pacman":
                                    pacman_r2.publish_r2(offer, offer_dir, catalog, PREFIX, ORIGIN, None, True, transport=o)
                                else:
                                    repository_r2.publish_r2(offer, offer_dir, catalog, PREFIX, ORIGIN, None, True, transport=o)
                            o.fail_after_put = None
                            return o, halt_distribution(version, None, channels=("preview",)), identity(empty), halted_gen

                    options = {"rehearsal": True, "catalog": catalog, "storage_prefix": PREFIX}
                    o0, plan0, _, _ = setup_origin("probe")
                    h_uploads: list[str] = []
                    b0 = o0.put
                    o0.put = lambda k, s, m=False: (h_uploads.append(k), b0(k, s, m))[1]
                    repository_withdrawal.apply(
                        repository_withdrawal.prepare(plan0, base_url=ORIGIN, transport=o0, **options),
                        ORIGIN, fetch=o0.fetch, transport=o0, **options,
                    )
                    self.assertGreaterEqual(len(h_uploads), 3)

                    for h_idx in range(len(h_uploads) - 1):
                        o1, plan1, want_gen, bad_gen = setup_origin(f"step{h_idx}")
                        seen_h = 0
                        b1 = o1.put
                        def fail_halt(key, source, mutable=False):
                            nonlocal seen_h
                            b1(key, source, mutable)
                            if seen_h == h_idx:
                                seen_h += 1
                                raise OSError(f"halt interrupted after upload #{h_idx} ({key})")
                            seen_h += 1
                        o1.put = fail_halt
                        with self.assertRaisesRegex(ValueError, "needs a retry"):
                            repository_withdrawal.apply(
                                repository_withdrawal.prepare(plan1, base_url=ORIGIN, transport=o1, **options),
                                ORIGIN, fetch=o1.fetch, transport=o1, **options,
                            )
                        o1.put = b1
                        rerun_rows = repository_withdrawal.prepare(plan1, base_url=ORIGIN, transport=o1, **options)
                        repository_withdrawal.apply(rerun_rows, ORIGIN, fetch=o1.fetch, transport=o1, **options)
                        self.assertEqual(o1.current(state_key)["generation"], want_gen)
                        self.assertEqual(o1.current(pending_key)["state"], "completed")
                        self.assertIn(f"{PREFIX}/withdrawn/{bad_gen}.json", o1.objects)
                        keep_rows = repository_withdrawal.prepare(plan1, base_url=ORIGIN, transport=o1, **options)
                        self.assertTrue(all(r["action"] == "keep" for r in keep_rows))

    def test_halt_refuses_when_public_index_cannot_be_read(self):
        origin = RehearsalOrigin()
        r1, d1 = self.assemble("deb", "1.2.2", self.work / "unreadable-pub-1.2.2")
        r2, d2 = self.assemble("deb", "1.2.3", self.work / "unreadable-pub-1.2.3")
        s1 = repository_r2.publish_r2(r1, d1, self.catalog, PREFIX, ORIGIN, None, True, transport=origin)
        origin.fail_after_put = "/pending.json"
        with self.assertRaises(OSError):
            repository_r2.publish_r2(r2, d2, self.catalog, PREFIX, ORIGIN, s1["generation"], True, transport=origin)
        origin.fail_after_put = None
        origin.fail_readback = "/InRelease"
        options = {"rehearsal": True, "catalog": self.catalog, "storage_prefix": PREFIX}
        plan = halt_distribution("1.2.3", "1.2.2", channels=("preview",))
        with self.assertRaises(OSError):
            repository_withdrawal.prepare(plan, base_url=ORIGIN, transport=origin, **options)


if __name__ == "__main__":
    unittest.main()
