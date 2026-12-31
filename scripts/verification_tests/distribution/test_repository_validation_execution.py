"""Linux repository validation, signed generation admission and publication safeguards."""

from __future__ import annotations

from contextlib import ExitStack
import gzip
import hashlib
from io import BytesIO, StringIO
import json
from pathlib import Path
import shutil
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch
import xml.etree.ElementTree as ET

from scripts.linux_release import (
    package_probe,
    pacman_r2,
    pacman_validation,
    r2_objects,
    release_repositories,
    repository_installation,
    repository_r2,
    repository_rehearsal,
    repository_remote,
    repository_validation,
    repository_withdrawal,
    rpm_metadata_rehearsal,
)
from scripts.linux_release.native_package_records import PACMAN_FIXTURE_CASES
from scripts.linux_release.repository_validation import admit, check_bytes, selected_object
from scripts.nix_cache import r2 as nix_r2
from scripts.verification_tests.distribution.native_repository_fixtures import (
    TESTDATA, generation, native_tools, trust)
from scripts.verification_tests.distribution.pacman_repository_fixtures import (
    generation as pacman_generation,
    trust as pacman_trust,
)
from scripts.verification_tests.distribution.test_package_probe_execution import HOST, package_tree


def rebind(receipt: dict, directory: Path) -> dict:
    """An attacker who also controls the receipt: inventory rows describe the changed files."""
    objects = [{"path": path.relative_to(directory).as_posix(), "sha256": hashlib.sha256(path.read_bytes()).hexdigest(),
                "size": path.stat().st_size}
               for path in sorted(directory.rglob("*")) if path.is_file() and path.name != "generation.json"]
    hashes = {row["path"]: row["sha256"] for row in objects}
    packages = [{**row, "sha256": hashes[row["file"]]} for row in receipt["packages"]]
    return {**receipt, "objects": objects, "packages": packages, "inventory_sha256": hashlib.sha256(
        json.dumps(objects, sort_keys=True, separators=(",", ":")).encode()).hexdigest()}


class RepositoryValidationTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.work = Path(temporary.name)
        self.catalog = trust(self.work / "trust")

    def refuses(self, receipt, directory, reason, catalog=None, rehearsal=True):
        with self.assertRaisesRegex(ValueError, reason):
            admit(receipt, directory, catalog or self.catalog, rehearsal)

    def test_committed_signed_generations_admit_only_under_their_selected_rehearsal_trust(self):
        receipt, directory = generation("deb-0.0.1", self.work)
        admit(receipt, directory, self.catalog, True)
        self.refuses(receipt, directory, "cross-trust", rehearsal=False)
        self.refuses({**receipt, "rehearsal": False}, directory, "cross-trust")
        self.refuses(receipt, directory, "selected signing identity", trust(self.work / "other", "other-keys.json"))

    def test_signatures_by_another_key_refuse_even_when_receipt_and_catalog_name_that_key(self):
        receipt, directory = generation("deb-0.0.1", self.work)
        other = trust(self.work / "other", "other-keys.json")
        fingerprint = json.loads(other.read_text())["generations"][0]["fingerprint"]
        self.refuses({**receipt, "key_fingerprint": fingerprint}, directory, "gpgv failed", other)
        swapped = json.loads(self.catalog.read_text())
        swapped["generations"][0]["public_key"] = "other-public.asc"
        shutil.copyfile(TESTDATA / "other-public.asc", self.catalog.parent / "other-public.asc")
        self.catalog.write_text(json.dumps(swapped))
        self.refuses(receipt, directory, "public key differs from the catalog")

    def test_inventory_refuses_extra_missing_changed_and_linked_objects_before_signature_checks(self):
        receipt, directory = generation("deb-0.0.1", self.work)
        package = directory / receipt["packages"][0]["file"]
        (directory / "unlisted").write_text("unexpected")
        self.refuses(receipt, directory, "unexpected files")
        (directory / "unlisted").unlink()
        original = package.read_bytes()
        package.write_bytes(original + b"changed")
        self.refuses(receipt, directory, "selected size")
        package.unlink()
        self.refuses(receipt, directory, "unexpected files")
        retained = self.work / "retained.deb"
        retained.write_bytes(original)
        package.symlink_to(retained)
        self.refuses(receipt, directory, "escapes its selected generation")
        row = receipt["objects"][0]
        for changed, reason in [({"objects": [row, row]}, "repeats an object"), ({"objects": []}, "inventory is empty"),
                                ({"inventory_sha256": "0" * 64}, "selected identity")]:
            with self.subTest(reason=reason):
                value = {**receipt, **changed}
                if "objects" in changed:
                    value = {**value, "inventory_sha256": hashlib.sha256(json.dumps(
                        value["objects"], sort_keys=True, separators=(",", ":")).encode()).hexdigest()}
                self.refuses(value, directory, reason)

    def test_signed_release_binds_package_indexes_by_hash_aliases_and_pool_bytes(self):
        index = "dists/preview/main/binary-amd64/Packages"
        for name, reason in [(index, "selected size"), ("pool/", "selected size"),
                             ("by-hash/SHA512", "SHA512 by-hash alias")]:
            with self.subTest(name=name):
                receipt, directory = generation("deb-0.0.1", self.work / name.replace("/", "-"))
                path = next(path for path in sorted(directory.rglob("*"))
                            if path.is_file() and name in path.relative_to(directory).as_posix())
                path.write_bytes(path.read_bytes() + b"\nchanged\n")
                self.refuses(rebind(receipt, directory), directory, reason)

    def test_release_and_inrelease_must_be_the_same_signed_content(self):
        receipt, directory = generation("deb-0.0.1", self.work / "release")
        release = directory / "dists/preview/Release"
        release.write_text(release.read_text().replace("Suite: preview", "Suite: stable"))
        self.refuses(rebind(receipt, directory), directory, "gpgv failed|InRelease differs")
        receipt, directory = generation("deb-0.0.1", self.work / "inrelease")
        shutil.copyfile(TESTDATA / "deb-0.0.2/dists/preview/InRelease", directory / "dists/preview/InRelease")
        self.refuses(rebind(receipt, directory), directory, "InRelease differs from the selected Release")
        receipt, directory = generation("deb-0.0.1", self.work / "detached")
        shutil.copyfile(TESTDATA / "deb-0.0.2/dists/preview/Release.gpg", directory / "dists/preview/Release.gpg")
        self.refuses(rebind(receipt, directory), directory, "gpgv failed")

    def test_signed_rpm_metadata_binds_every_listed_metadata_object(self):
        native_tools("rpm", "rpmkeys", "gpg")
        receipt, directory = generation("rpm-0.0.1", self.work / "unchanged")
        admit(receipt, directory, self.catalog, True)
        for kind in ("primary", "filelists", "other"):
            with self.subTest(metadata=kind):
                receipt, directory = generation("rpm-0.0.1", self.work / kind)
                matches = list(directory.glob(f"repodata/*-{kind}.xml*"))
                self.assertTrue(matches, f"fixture missing {kind} metadata object")
                matches[0].write_bytes(matches[0].read_bytes() + b"changed")
                self.refuses(rebind(receipt, directory), directory, "selected size|checksum")
        receipt, directory = generation("rpm-0.0.1", self.work / "repomd")
        metadata = directory / "repodata/repomd.xml"
        metadata.write_bytes(metadata.read_bytes().replace(b"<revision>", b"<revision>1"))
        self.refuses(rebind(receipt, directory), directory, "gpgv failed")

    def test_rpm_packages_require_the_selected_signature(self):
        native_tools("rpm", "rpmkeys", "gpg")
        receipt, directory = generation("rpm-0.0.1", self.work / "signed")
        admit(receipt, directory, self.catalog, True)
        package = directory / receipt["packages"][0]["file"]
        shutil.copyfile(TESTDATA / "inputs" / package.name, package)
        self.refuses(rebind(receipt, directory), directory, "no OpenPGP signature")

    def test_object_paths_and_sizes_are_exact(self):
        receipt, directory = generation("deb-0.0.1", self.work)
        path = directory / receipt["objects"][0]["path"]
        for name in ["../escape", str(path), "dists/../" + receipt["objects"][0]["path"], ""]:
            with self.subTest(name=name), self.assertRaises(ValueError):
                selected_object(directory, name)
        digest = hashlib.sha256(path.read_bytes()).hexdigest()
        check_bytes(path, digest, path.stat().st_size)
        for size in [True, -1, path.stat().st_size - 1, path.stat().st_size + 1]:
            with self.subTest(size=size), self.assertRaises(ValueError):
                check_bytes(path, digest, size)


def _empty_deb_receipt(receipt: dict, directory: Path) -> dict:
    """Clear all Packages indexes in a deb generation directory and rebind inventory hashes."""
    for packages_path in directory.glob("dists/*/main/binary-*/Packages"):
        packages_path.write_bytes(b"")
        gz = packages_path.with_name("Packages.gz")
        gz_bytes = gzip.compress(b"", mtime=0)
        gz.write_bytes(gz_bytes)
        for algo in ("SHA256", "SHA512"):
            by_hash = packages_path.parent / "by-hash" / algo
            for stale in list(by_hash.iterdir()):
                stale.unlink()
        for path in (packages_path, gz):
            raw = path.read_bytes()
            for algo in ("SHA256", "SHA512"):
                digest_hex = hashlib.new(algo.lower(), raw).hexdigest()
                by_hash = packages_path.parent / "by-hash" / algo
                (by_hash / digest_hex).write_bytes(raw)
    release_path = next(directory.glob("dists/*/Release"))
    lines = []
    in_sha256 = False
    dist_dir = release_path.parent
    for line in release_path.read_text().splitlines():
        if line.startswith("SHA256:"):
            in_sha256 = True
            lines.append(line)
            for rel in sorted(
                p.relative_to(dist_dir).as_posix()
                for p in dist_dir.rglob("*")
                if p.is_file() and p.name in {"Packages", "Packages.gz"}
            ):
                raw = (dist_dir / rel).read_bytes()
                lines.append(f" {hashlib.sha256(raw).hexdigest()} {len(raw)} {rel}")
            continue
        if in_sha256 and line.startswith(" "):
            continue
        in_sha256 = False
        lines.append(line)
    release_text = "\n".join(lines) + "\n"
    release_path.write_text(release_text)
    (dist_dir / "InRelease").write_text(
        "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256\n\n"
        + release_text
        + "-----BEGIN PGP SIGNATURE-----\nfixture\n-----END PGP SIGNATURE-----\n"
    )
    return rebind(receipt, directory)


def _empty_rpm_receipt(receipt: dict, directory: Path) -> dict:
    """Replace primary.xml.gz with an empty package list and update repomd.xml checksum/size."""
    [primary] = list(directory.glob("repodata/*-primary.xml.gz"))
    empty_xml = b'<?xml version="1.0" encoding="UTF-8"?>\n<metadata xmlns="http://linux.duke.edu/metadata/common" packages="0"/>\n'
    empty_gz = gzip.compress(empty_xml, mtime=0)
    primary.write_bytes(empty_gz)
    repomd = directory / "repodata/repomd.xml"
    tree = ET.fromstring(repomd.read_bytes())
    ns = {"repo": "http://linux.duke.edu/metadata/repo"}
    for item in tree.findall("repo:data", ns):
        if item.get("type") == "primary":
            item.find("repo:checksum", ns).text = hashlib.sha256(empty_gz).hexdigest()
            item.find("repo:size", ns).text = str(len(empty_gz))
            open_cs = item.find("repo:open-checksum", ns)
            if open_cs is not None:
                open_cs.text = hashlib.sha256(empty_xml).hexdigest()
            open_sz = item.find("repo:open-size", ns)
            if open_sz is not None:
                open_sz.text = str(len(empty_xml))
    repomd.write_bytes(ET.tostring(tree, encoding="utf-8", xml_declaration=True))
    return rebind(receipt, directory)


class RetainedGenerationAndUploadOrderTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.work = Path(temporary.name)
        self.catalog = trust(self.work / "trust")

    def test_retained_generations_skips_unfinished_folder_without_manifest(self):
        receipt, _ = generation("deb-0.0.1", self.work / "deb")
        good_id = hashlib.sha256(repository_withdrawal.encoded(receipt)).hexdigest()
        unfinished_id = "f" * 64
        prefix_root = "release-system-tests/unfinished-gen/generations/"

        def fake_read(key, _directory):
            if key == f"{prefix_root}{unfinished_id}/generation.json":
                return None
            if key == f"{prefix_root}{good_id}/generation.json":
                return receipt
            return None

        records = repository_withdrawal.retained_generations(
            fake_read,
            self.work,
            enumerate_prefixes=lambda _p: [f"{prefix_root}{unfinished_id}/", f"{prefix_root}{good_id}/"],
            storage_prefix="release-system-tests/unfinished-gen",
        )
        self.assertEqual(records, [receipt])

        # A corrupt non-dict manifest must still raise.
        with self.assertRaisesRegex(ValueError, "retained generation manifest is unavailable"):
            repository_withdrawal.retained_generations(
                lambda _k, _d: ["not-a-dict"],
                self.work,
                enumerate_prefixes=lambda _p: [f"{prefix_root}{good_id}/"],
                storage_prefix="release-system-tests/unfinished-gen",
            )

    def test_generation_json_is_uploaded_last_for_deb_rpm_pacman_and_retain_generation(self):
        for name in ("deb-0.0.1", "rpm-0.0.1"):
            with self.subTest(fixture=name):
                receipt, directory = generation(name, self.work / name)
                uploaded_keys: list[str] = []

                transport = SimpleNamespace(
                    current=lambda _k, _d: None,
                    put=lambda key, _source, _mutable=False: uploaded_keys.append(key),
                    public_bytes=lambda *_a, **_kw: None,
                )

                with patch("scripts.linux_release.repository_validation.verify"):
                    repository_r2.publish_r2(
                        receipt,
                        directory,
                        self.catalog,
                        "release-system-tests/order",
                        "https://rehearsal.example.invalid",
                        None,
                        True,
                        "publish",
                        "stage",
                        transport=transport,
                    )
                gen_keys = [k for k in uploaded_keys if "/generations/" in k]
                self.assertTrue(gen_keys)
                self.assertTrue(gen_keys[-1].endswith("/generation.json"), gen_keys)

                retain_keys: list[str] = []
                with patch("scripts.linux_release.repository_validation.verify"):
                    release_repositories.retain_generation(
                        receipt,
                        directory,
                        "https://rehearsal.example.invalid",
                        self.catalog,
                        "release-system-tests/order",
                        True,
                        upload=lambda k, _s: retain_keys.append(k),
                        verify=lambda *_a, **_kw: None,
                    )
                self.assertTrue(retain_keys)
                self.assertTrue(retain_keys[-1].endswith("/generation.json"), retain_keys)

        # Pacman generation upload order.
        p_catalog = pacman_trust(self.work / "pacman-trust")
        p_receipt, p_dir = pacman_generation("pacman-0.0.1-x86_64", self.work / "pacman-0.0.1")
        p_keys: list[str] = []
        p_transport = SimpleNamespace(
            current=lambda _k, _d: None,
            put=lambda key, _source, _mutable=False: p_keys.append(key),
            public_bytes=lambda *_a, **_kw: None,
        )
        pacman_r2.publish_r2(
            p_receipt,
            p_dir,
            p_catalog,
            "release-system-tests/order",
            "https://rehearsal.example.invalid",
            None,
            True,
            "publish",
            "stage",
            transport=p_transport,
        )
        p_gen_keys = [k for k in p_keys if "/generations/" in k]
        self.assertTrue(p_gen_keys)
        self.assertTrue(p_gen_keys[-1].endswith("/generation.json"), p_gen_keys)


class PublishValidationAndIndexMatchingTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.work = Path(temporary.name)
        self.catalog = trust(self.work / "trust")

    def test_publish_validates_all_rows_architecture_and_channel_before_first_upload(self):
        planned = [
            {"name": "deb", "family": "deb", "manifest": {"packages": [{"architecture": "amd64"}]}},
            {"name": "pacman-x86_64", "family": "pacman", "manifest": {"architecture": "x86_64", "packages": []}},
            {"name": "pacman-aarch64", "family": "pacman", "manifest": {"architecture": "aarch64", "packages": []}},
            {"name": "deb-withdrawal", "family": "deb", "manifest": {"packages": []}},
            {"name": "pacman-x86_64-withdrawal", "family": "pacman", "manifest": {"architecture": "x86_64", "packages": []}},
            {"name": "pacman-aarch64-withdrawal", "family": "pacman", "manifest": {"architecture": "aarch64", "packages": []}},
        ]

        def build_tree(root: Path, overrides: dict[str, dict]) -> None:
            root.mkdir(parents=True, exist_ok=True)
            index_rows = []
            for row in planned:
                rel = f"preview/{row['name']}"
                row_dir = root / rel
                row_dir.mkdir(parents=True)
                receipt = {"family": row["family"], "channel": "preview", "version": "0.0.1", "packages": []}
                if row["family"] == "pacman":
                    receipt["architecture"] = row["manifest"]["architecture"]
                receipt.update(overrides.get(row["name"], {}))
                (row_dir / "generation.json").write_text(json.dumps(receipt))
                index_rows.append({"name": rel, "family": row["family"]})
            (root / "generations.json").write_text(json.dumps(index_rows))

        fake_transport = SimpleNamespace(current=lambda *_a, **_kw: None)
        cases = (
            ("offer-arch", {"pacman-aarch64": {"architecture": "x86_64"}}),
            ("offer-channel", {"pacman-aarch64": {"channel": "stable"}}),
            ("companion-arch", {"pacman-aarch64-withdrawal": {"architecture": "x86_64"}}),
            ("companion-channel", {"pacman-aarch64-withdrawal": {"channel": "stable"}}),
        )
        for label, overrides in cases:
            with self.subTest(case=label):
                gen_root = self.work / f"generations-{label}"
                build_tree(gen_root, overrides)
                retain_calls, publish_calls = [], []
                with (
                    patch.object(release_repositories, "plan", return_value=planned),
                    patch.object(release_repositories.ReleaseAuthority, "check", return_value=None),
                ):
                    with self.assertRaisesRegex(ValueError, "architecture|channel|differs"):
                        release_repositories.publish(
                            [gen_root],
                            self.work,
                            "0.0.1",
                            "a" * 40,
                            ["preview"],
                            "https://rehearsal.example.invalid",
                            lambda _src: None,
                            publishers={
                                "deb": lambda *a, **kw: publish_calls.append(("deb", a)),
                                "pacman": lambda *a, **kw: publish_calls.append(("pacman", a)),
                            },
                            retain=lambda *a, **kw: retain_calls.append(a),
                            rehearsal=True,
                            catalog=self.catalog,
                            storage_prefix="release-system-tests/preflight",
                            transport=fake_transport,
                        )
                self.assertEqual(retain_calls, [], f"{label}: must fail before retaining any companion withdrawal")
                self.assertEqual(publish_calls, [], f"{label}: must fail before publishing any earlier family")

        # Valid whole-tree control passes preflight and invokes publishers.
        valid_root = self.work / "generations-valid"
        build_tree(valid_root, {})
        retain_calls, publish_calls = [], []
        with (
            patch.object(release_repositories, "plan", return_value=planned),
            patch.object(release_repositories.ReleaseAuthority, "check", return_value=None),
        ):
            release_repositories.publish(
                [valid_root],
                self.work,
                "0.0.1",
                "a" * 40,
                ["preview"],
                "https://rehearsal.example.invalid",
                lambda _src: None,
                publishers={
                    "deb": lambda *a, **kw: publish_calls.append(("deb", a)) or {},
                    "pacman": lambda *a, **kw: publish_calls.append(("pacman", a)) or {},
                },
                retain=lambda *a, **kw: retain_calls.append(a),
                rehearsal=True,
                catalog=self.catalog,
                storage_prefix="release-system-tests/preflight",
                transport=fake_transport,
            )
        self.assertEqual(len(retain_calls), 3)
        self.assertEqual(len(publish_calls), 3)

    def test_apt_admit_requires_indexed_packages_to_match_manifest_and_allows_empty_withdrawal(self):
        # Empty Packages index beside non-empty receipt["packages"] must be refused.
        deb_receipt, deb_dir = generation("deb-0.0.1", self.work / "deb-empty-idx")
        tampered_deb = _empty_deb_receipt(deb_receipt, deb_dir)
        with patch.object(repository_validation, "verify"):
            with self.assertRaisesRegex(ValueError, "package index|selected packages"):
                repository_validation.admit(tampered_deb, deb_dir, self.catalog, True)

        # Empty withdrawal generation for APT (no .deb files in objects, packages == []) must stay valid.
        deb_w_receipt, deb_w_dir = generation("deb-0.0.1", self.work / "deb-withdrawal")
        for pkg in list(deb_w_dir.glob("pool/**/*.deb")):
            pkg.unlink()
        deb_w_empty = _empty_deb_receipt({**deb_w_receipt, "packages": []}, deb_w_dir)
        with patch.object(repository_validation, "verify"):
            repository_validation.admit(deb_w_empty, deb_w_dir, self.catalog, True)

    def test_apt_admit_requires_packages_gz_to_decompress_to_packages(self):
        deb_receipt, deb_dir = generation("deb-0.0.1", self.work / "deb-stale-gz")
        packages_path = next(deb_dir.glob("dists/*/main/binary-*/Packages"))
        gz_path = packages_path.with_name("Packages.gz")
        stale_gz = gzip.compress(b"", mtime=0)
        gz_path.write_bytes(stale_gz)
        for algo in ("SHA256", "SHA512"):
            by_hash = packages_path.parent / "by-hash" / algo
            for stale in list(by_hash.iterdir()):
                stale.unlink()
        for path in (packages_path, gz_path):
            raw = path.read_bytes()
            for algo in ("SHA256", "SHA512"):
                (packages_path.parent / "by-hash" / algo / hashlib.new(algo.lower(), raw).hexdigest()).write_bytes(raw)
        release_path = next(deb_dir.glob("dists/*/Release"))
        dist_dir = release_path.parent
        lines = []
        in_sha256 = False
        for line in release_path.read_text().splitlines():
            if line.startswith("SHA256:"):
                in_sha256 = True
                lines.append(line)
                for rel in sorted(
                    p.relative_to(dist_dir).as_posix()
                    for p in dist_dir.rglob("*")
                    if p.is_file() and p.name in {"Packages", "Packages.gz"}
                ):
                    raw = (dist_dir / rel).read_bytes()
                    lines.append(f" {hashlib.sha256(raw).hexdigest()} {len(raw)} {rel}")
                continue
            if in_sha256 and line.startswith(" "):
                continue
            in_sha256 = False
            lines.append(line)
        release_path.write_text("\n".join(lines) + "\n")
        tampered = rebind(deb_receipt, deb_dir)
        with patch.object(repository_validation, "verify"):
            with self.assertRaisesRegex(ValueError, "Packages\\.gz"):
                repository_validation.admit(tampered, deb_dir, self.catalog, True)

    def test_rpm_admit_requires_indexed_packages_to_match_manifest_and_allows_empty_withdrawal(self):
        # Empty primary.xml.gz beside non-empty receipt["packages"] must be refused.
        rpm_receipt, rpm_dir = generation("rpm-0.0.1", self.work / "rpm-empty-primary")
        tampered_rpm = _empty_rpm_receipt(rpm_receipt, rpm_dir)
        with patch.object(repository_validation, "verify"):
            with self.assertRaisesRegex(ValueError, "primary metadata|selected packages"):
                repository_validation.admit(tampered_rpm, rpm_dir, self.catalog, True)

        # Empty withdrawal generation for RPM (no .rpm files in objects, packages == []) must stay valid.
        rpm_w_receipt, rpm_w_dir = generation("rpm-0.0.1", self.work / "rpm-withdrawal")
        for pkg in list(rpm_w_dir.glob("pool/**/*.rpm")):
            pkg.unlink()
        rpm_w_empty = _empty_rpm_receipt({**rpm_w_receipt, "packages": []}, rpm_w_dir)
        with patch.object(repository_validation, "verify"):
            repository_validation.admit(rpm_w_empty, rpm_w_dir, self.catalog, True)


class NegativeCaseAndRehearsalGuardTests(unittest.TestCase):
    def test_rpm_metadata_rehearsal_requires_spelling_error_diagnostic_not_any_nonzero_exit(self):
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            fake_assembler = SimpleNamespace(
                BOOTSTRAP={"path": "bin/pw"},
                rpm_spec=lambda *_a: "Name: painted-wolf-code\nSummary: Fast local workbench\n",
                tauri_metadata=lambda *_a: {"shortDescription": "Fast local workbench"},
            )

            def fake_run(cmd):
                if cmd[0] == "rpmbuild":
                    rpmdir = Path(cmd[cmd.index("--define") + 1].split()[1])
                    for idx, arg in enumerate(cmd):
                        if arg == "--define" and cmd[idx + 1].startswith("_rpmdir "):
                            rpmdir = Path(cmd[idx + 1].split(" ", 1)[1])
                    (rpmdir / "painted-wolf-code-1.0.0-1.x86_64.rpm").write_bytes(b"fake-rpm")
                    return subprocess.CompletedProcess(cmd, 0, "", "")
                # rpmlint: succeed for current, fail with unrelated config error (no spelling-error) for spelling-error!
                if "spelling-error" in str(cmd[-1]):
                    return subprocess.CompletedProcess(cmd, 2, "", "rpmlint: error: invalid config")
                return subprocess.CompletedProcess(cmd, 0, "0 errors, 0 warnings\n", "")

            with (
                patch.object(rpm_metadata_rehearsal.metadata_fixture, "native_architecture", return_value="x86_64"),
                patch.object(rpm_metadata_rehearsal.subprocess, "check_output", return_value="2.5.0\n"),
                patch.object(rpm_metadata_rehearsal.metadata_fixture, "assembler", return_value=fake_assembler),
                patch.object(rpm_metadata_rehearsal.metadata_fixture, "payload", return_value=work / "payload"),
                patch.object(rpm_metadata_rehearsal, "run", side_effect=fake_run),
            ):
                with self.assertRaisesRegex(ValueError, "spelling-error"):
                    rpm_metadata_rehearsal.rehearse(work)

    def test_package_probe_refuses_signal_killed_baseline(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            tree, _ = package_tree(root)
            policy = root / "policy"
            policy.write_text("1\n")
            calls = []

            def fake_diag(_binding):
                calls.append(len(calls))
                if len(calls) == 1:
                    return subprocess.CompletedProcess(["pw"], -9, b"", b"killed")
                return subprocess.CompletedProcess(["pw"], 0, b"ok", b"")

            with (
                patch.object(package_probe, "POLICY", policy),
                patch.object(package_probe, "authority", return_value={"kind": "owned-disposable-guest"}),
                patch.object(package_probe, "fixed_diagnostic", side_effect=fake_diag),
                patch.object(package_probe, "profiles", return_value=[]),
                patch.object(package_probe.subprocess, "run", side_effect=AssertionError("must not invoke host subprocess.run")) as run_mock,
            ):
                report = package_probe.run(tree, require_baseline_refusal=True, host=HOST)
            self.assertEqual(report["status"], "failed", report)
            self.assertIn("signal", report.get("error", {}).get("message", "").lower(), report)
            run_mock.assert_not_called()

    def _run_rehearsal_with_wrong_key_installer(self, work: Path, wrong_key_install):
        local_active: dict[str, dict] = {}
        local_withdrawn: set[tuple[str, str]] = set()
        serial = 0

        def fixture(directory, version):
            paths = {}
            for family in ("deb", "rpm"):
                path = directory / f"{family}-{version}"
                path.write_bytes(f"{family}-{version}".encode())
                paths[family] = path
            return {**paths, "architecture": "amd64"}

        def ephemeral_catalog(path):
            path.parent.mkdir(parents=True, exist_ok=True)
            pub = path.parent / "public.asc"
            pub.write_text("fixture-key\n")
            path.write_text(json.dumps({
                "signing_generation": 1,
                "generations": [{"generation": 1, "public_key": pub.name}],
            }))
            return path

        def assemble(family, manifest, _source_parent, destination, *_args):
            destination.mkdir()
            source = manifest["packages"][0]
            (destination / source["file"]).write_bytes(b"package")
            return {**manifest, "family": family, "channel": "preview", "objects": ["object"], "signer": str(_args[1])}

        def admit(receipt, destination, catalog, rehearsal=False):
            selected = destination / receipt["packages"][0]["file"]
            if not rehearsal or str(catalog) != receipt["signer"] or not selected.is_file() or selected.read_bytes() != b"package":
                raise ValueError("repository receipt did not match selected bytes and trust")

        def publish(receipt, _directory, _store, _origin, catalog, previous, _rehearsal, operation="publish"):
            nonlocal serial
            family = receipt["family"]
            if previous != local_active.get(family, {}).get("generation"):
                raise ValueError("stale repository activation")
            if str(catalog) != receipt["signer"]:
                raise ValueError("wrong signing catalog")
            if operation == "publish" and (
                (family, receipt["version"]) in local_withdrawn
                or (family in local_active and local_active[family]["signer"] != receipt["signer"])
            ):
                raise ValueError("withdrawn version or changed signer")
            if operation == "withdraw":
                local_withdrawn.add((family, local_active[family]["version"]))
            serial += 1
            local_active[family] = {"generation": str(serial), "version": receipt["version"], "signer": receipt["signer"]}
            return {"generation": str(serial)}

        def install(family, root, uri, certificate, catalog, package, version):
            if root.name.endswith("wrong-key-root"):
                return wrong_key_install(family, root, uri, certificate, catalog, package, version)
            return None

        with ExitStack() as patches:
            for name, replacement in {
                "fixtures": fixture,
                "ephemeral": ephemeral_catalog,
                "assemble": assemble,
                "admit": admit,
                "publish": publish,
                "install_apt": lambda *a: install("deb", *a),
                "install_dnf": lambda *a: install("rpm", *a),
                "rehearse_setup": lambda *_a: None,
                "rehearse_setup_upgrade": lambda *_a: None,
                "digest": lambda _p: "f" * 64,
            }.items():
                patches.enter_context(patch.object(repository_rehearsal, name, replacement))
            return repository_rehearsal.rehearse(work, "https://127.0.0.1:1234", work / "cert")

    def test_rehearsal_fails_when_wrong_key_step_hits_plain_called_process_error_or_non_signature_failure(self):
        with self.subTest(case="cleanup_or_query_called_process_error"):
            with tempfile.TemporaryDirectory() as tmp:
                def plain_cpe(_family, *_args):
                    raise subprocess.CalledProcessError(1, ["sudo", "chown"])

                with self.assertRaises(subprocess.CalledProcessError):
                    self._run_rehearsal_with_wrong_key_installer(Path(tmp), plain_cpe)

        with self.subTest(case="apt_connection_failure_is_not_wrong_key_refusal"):
            with tempfile.TemporaryDirectory() as tmp:
                work = Path(tmp)

                def apt_connection_error(family, root, uri, cert, catalog, package, version):
                    if family != "deb":
                        return None
                    with (
                        patch.object(repository_installation, "selection", return_value=({}, catalog.parent / "public.asc")),
                        patch.object(repository_installation.subprocess, "check_output", return_value="amd64\n"),
                        patch.object(
                            repository_installation.subprocess,
                            "run",
                            side_effect=subprocess.CalledProcessError(
                                100,
                                ["apt-get", "update"],
                                stderr=b"E: Failed to fetch https://127.0.0.1/InRelease  Could not connect to 127.0.0.1\n",
                            ),
                        ),
                        patch.object(repository_installation, "restore_owner"),
                    ):
                        repository_installation.apt(root, uri, cert, catalog, package, version)

                with self.assertRaises(subprocess.CalledProcessError) as ctx:
                    self._run_rehearsal_with_wrong_key_installer(work, apt_connection_error)
                self.assertNotIsInstance(ctx.exception, getattr(repository_installation, "PackageManagerRefusal", ()))

        with self.subTest(case="dnf_connection_failure_is_not_wrong_key_refusal"):
            with tempfile.TemporaryDirectory() as tmp:
                work = Path(tmp)

                def dnf_connection_error(family, root, uri, cert, catalog, package, version):
                    if family == "deb":
                        refusal_cls = getattr(repository_installation, "PackageManagerRefusal", None)
                        if refusal_cls is not None:
                            raise refusal_cls(100, ["apt-get", "update"], detail="NO_PUBKEY E924B81E24DA3318")
                        raise subprocess.CalledProcessError(100, ["apt-get", "update"])
                    with (
                        patch.object(repository_installation, "selection", return_value=({}, catalog.parent / "public.asc")),
                        patch.object(
                            repository_installation.subprocess,
                            "run",
                            side_effect=subprocess.CalledProcessError(
                                1,
                                ["dnf", "install"],
                                stderr=b"Error: Failed to download metadata for repo 'paintedwolf-fixture': Curl error (7)\n",
                            ),
                        ),
                        patch.object(repository_installation, "restore_owner"),
                    ):
                        repository_installation.dnf(root, uri, cert, catalog, package, version)

                with self.assertRaises(subprocess.CalledProcessError) as ctx:
                    self._run_rehearsal_with_wrong_key_installer(work, dnf_connection_error)
                self.assertNotIsInstance(ctx.exception, getattr(repository_installation, "PackageManagerRefusal", ()))

    def test_package_manager_refusal_captures_real_apt_and_dnf_signature_diagnostics(self):
        with self.subTest(manager="apt"), tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            catalog = trust(work / "trust")
            apt_stderr = (
                b"W: OpenPGP signature verification failed: https://127.0.0.1/preview InRelease: "
                b"The following signatures couldn't be verified because the public key is not available: "
                b"NO_PUBKEY E924B81E24DA3318\n"
                b"E: The repository 'https://127.0.0.1/preview InRelease' is not signed.\n"
            )
            with (
                patch.object(repository_installation.subprocess, "check_output", return_value="amd64\n"),
                patch.object(
                    repository_installation.subprocess,
                    "run",
                    side_effect=subprocess.CalledProcessError(100, ["apt-get", "update"], stderr=apt_stderr),
                ),
                patch.object(repository_installation, "restore_owner"),
            ):
                with self.assertRaises(repository_installation.PackageManagerRefusal) as ctx:
                    repository_installation.apt(work / "apt-root", "https://example.invalid/deb", None, catalog, "pkg", "0.0.1")
            self.assertEqual(ctx.exception.reason, "signature_refused")
            self.assertIn("NO_PUBKEY", ctx.exception.detail)
            self.assertIn("NO_PUBKEY", str(ctx.exception))

        with self.subTest(manager="dnf"), tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            catalog = trust(work / "trust")
            dnf_stderr = (
                b"Error: Failed to download metadata for repo 'paintedwolf-fixture': "
                b"repomd.xml GPG signature verification error: Bad GPG signature\n"
            )
            with (
                patch.object(
                    repository_installation.subprocess,
                    "run",
                    side_effect=subprocess.CalledProcessError(1, ["dnf", "install"], stderr=dnf_stderr),
                ),
                patch.object(repository_installation, "restore_owner"),
            ):
                with self.assertRaises(repository_installation.PackageManagerRefusal) as ctx:
                    repository_installation.dnf(work / "dnf-root", "https://example.invalid/mirrorlist", None, catalog, "pkg", "0.0.1")
            self.assertEqual(ctx.exception.reason, "signature_refused")
            self.assertIn("Bad GPG signature", ctx.exception.detail)
            self.assertIn("Bad GPG signature", str(ctx.exception))

        with self.subTest(case="rehearsal_refusal_requires_typed_reason"):
            from scripts.release_assembly.refusal import RefusalError, require_refusal

            detail = require_refusal(
                lambda: (_ for _ in ()).throw(RefusalError("signature_refused", "bad sig")),
                label="typed",
                expected="signature_refused",
            )
            self.assertEqual(detail, "bad sig")
            with self.assertRaises(ValueError):
                require_refusal(
                    lambda: (_ for _ in ()).throw(ValueError("signature_refused in untyped message")),
                    label="untyped",
                    expected="signature_refused",
                )
            with self.assertRaises(RefusalError):
                require_refusal(
                    lambda: (_ for _ in ()).throw(RefusalError("other_reason", "different")),
                    label="wrong reason",
                    expected="signature_refused",
                )

    def test_repository_remote_refuses_receipt_without_required_cases_and_generations(self):
        complete_receipt = {
            "format_version": 1,
            "rehearsal": True,
            "application_qualified": False,
            "cases": [*PACMAN_FIXTURE_CASES],
            "generations": [{"version": "0.0.1"}],
        }
        bad_receipts = [
            ("missing_format_version", {k: v for k, v in complete_receipt.items() if k != "format_version"}),
            ("missing_cases", {k: v for k, v in complete_receipt.items() if k != "cases"}),
            ("first_case_only", {**complete_receipt, "cases": ["native-makepkg"]}),
            ("last_case_absent", {**complete_receipt, "cases": complete_receipt["cases"][:-1]}),
            ("missing_generations", {k: v for k, v in complete_receipt.items() if k != "generations"}),
            ("bool_format_version", {**complete_receipt, "format_version": True}),
            ("float_format_version", {**complete_receipt, "format_version": 1.0}),
            ("empty_generation_entry", {**complete_receipt, "generations": [{}]}),
        ]
        for label, partial in bad_receipts:
            with self.subTest(case=label), tempfile.TemporaryDirectory() as tmp:
                work = Path(tmp)
                receipt_out = work / "out.json"
                identity = work / "id_ed25519"
                known_hosts = work / "known_hosts"
                identity.write_text("key")
                known_hosts.write_text("host")

                def fake_check_output(cmd, **_kwargs):
                    if "mktemp" in cmd[-1]:
                        return "/tmp/paintedwolf-repository-check.AbCd1234\n"
                    if "cat " in cmd[-1]:
                        return json.dumps(partial).encode()
                    raise AssertionError(f"unexpected ssh command: {cmd}")

                argv = [
                    "repository_remote",
                    "--receipt", str(receipt_out),
                    "--ssh-host", "host.example.invalid",
                    "--ssh-port", "22",
                    "--ssh-identity", str(identity),
                    "--ssh-known-hosts", str(known_hosts),
                ]
                stderr_buf = StringIO()
                with (
                    patch("sys.argv", argv),
                    patch("sys.stderr", stderr_buf),
                    patch.object(repository_remote.subprocess, "check_output", side_effect=fake_check_output),
                    patch.object(repository_remote.subprocess, "run", return_value=subprocess.CompletedProcess([], 0)),
                ):
                    with self.assertRaises(SystemExit) as ctx:
                        repository_remote.main()
                self.assertEqual(ctx.exception.code, 1)
                self.assertIn("remote receipt differs from the selected fixture scope", stderr_buf.getvalue())
                self.assertFalse(receipt_out.exists())


class LowReportedControlsTests(unittest.TestCase):
    def test_r2_public_bytes_requires_exact_cache_control_directive_not_substring(self):
        class _Resp(BytesIO):
            def __init__(self, data: bytes, cache_control: str):
                super().__init__(data)
                self.headers = {"Cache-Control": cache_control}

        for mutable, header in (
            (False, "public, max-age=60, x-immutable"),
            (True, "public, x-no-store"),
        ):
            with self.subTest(mutable=mutable, header=header), tempfile.TemporaryDirectory() as tmp:
                path = Path(tmp) / "obj"
                path.write_bytes(b"payload")
                with (
                    patch.object(r2_objects.urllib.request, "urlopen", side_effect=lambda *a, **kw: _Resp(b"payload", header)),
                    patch.object(r2_objects.time, "sleep"),
                ):
                    with self.assertRaisesRegex(ValueError, "did not converge"):
                        r2_objects.public_bytes("https://example.invalid/obj", path, mutable=mutable, attempts=1)

    def test_nix_cache_r2_listing_refuses_two_step_continuation_token_cycle(self):
        client = object.__new__(nix_r2.R2Transport)
        client.prefix = "release-system-tests/nix"
        calls = 0

        def fake_aws(*args):
            nonlocal calls
            calls += 1
            if calls > 5:
                raise RuntimeError("infinite pagination cycle")
            if "--continuation-token" not in args:
                return json.dumps({"Contents": [], "IsTruncated": True, "NextContinuationToken": "tok-a"})
            tok = args[args.index("--continuation-token") + 1]
            next_tok = "tok-b" if tok == "tok-a" else "tok-a"
            return json.dumps({"Contents": [], "IsTruncated": True, "NextContinuationToken": next_tok})

        client._aws = fake_aws
        with self.assertRaisesRegex(ValueError, "did not advance"):
            client.listing()

    def test_pacman_validation_uses_channel_repository_suffix_from_release_channels(self):
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            catalog = pacman_trust(work / "trust")
            receipt, _ = pacman_generation("pacman-0.0.1-x86_64", work / "p")
            custom_channels = {
                "preview": {
                    "prerelease": True,
                    "also_publishes": [],
                    "cask": "painted-wolf-code@preview.rb",
                    "repository_suffix": "-custom",
                    "download_page": "/download/preview/",
                },
                "stable": {
                    "prerelease": False,
                    "also_publishes": [],
                    "cask": "painted-wolf-code.rb",
                    "repository_suffix": "",
                    "download_page": "/download/",
                },
            }
            custom_receipt = {**receipt, "repository": "painted-wolf-code-custom"}
            with patch.object(pacman_validation, "release_channels", return_value=custom_channels):
                rows = pacman_validation.validate_manifest(custom_receipt, catalog, True)
            self.assertTrue(rows)


if __name__ == "__main__":
    unittest.main()
