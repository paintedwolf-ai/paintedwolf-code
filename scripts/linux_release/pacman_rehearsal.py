"""Rehearse native makepkg and signed pacman repository formats without publication."""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import platform
import subprocess
import tempfile
import uuid

from .native_package_records import PackageInput, PacmanSelection, RepositoryRehearsal
from .openpgp import ephemeral
from .repository_remote import PACKAGE, PacmanCommandFailure, install
from .pacman_repository import assemble
from .pacman_validation import admit
from .pacman_publication import publish
from .pacman_r2 import publish_r2
from .r2_objects import (ImmutableObjectConflict, cleanup_rehearsal_prefix, rehearsal_environment, warm_absence,
                         tamper_fixture_object, delete_fixture_object, put, public_bytes)
from .repository_objects import replace
from .signing import digest


def _assert_no_installed_effect(root: Path, package: str) -> None:
    if (root / "usr/share" / package / "value").exists():
        raise ValueError(f"refused pacman root unexpectedly installed payload: {root}")
    local_db = root / "db/local"
    if local_db.is_dir() and any(local_db.glob(f"{package}-*")):
        raise ValueError(f"refused pacman root unexpectedly recorded package in local db: {root}")


def rejected(action):
    try:
        action()
    except (ValueError, OSError, KeyError):
        return
    raise ValueError("invalid pacman generation was admitted")


def rehearse(work: Path, r2_origin: str | None = None):
    storage_prefix = "release-system-tests/pacman-repositories-" + uuid.uuid4().hex
    if r2_origin is not None:
        print("Pacman repository rehearsal prefix: " + storage_prefix, flush=True)
    try:
        return _rehearse_with_prefix(work, r2_origin, storage_prefix)
    finally:
        if r2_origin is not None:
            deleted = cleanup_rehearsal_prefix(storage_prefix)
            print(f"Pacman repository rehearsal exact-key cleanup verified ({deleted} objects deleted)", flush=True)


def _rehearse_with_prefix(work: Path, r2_origin: str | None, storage_prefix: str):
    previous_signing_key = os.environ.pop("LINUX_PACKAGE_SIGNING_KEY", None)
    try:
        return _run_rehearsal_with_prefix(work, r2_origin, storage_prefix)
    finally:
        if previous_signing_key is not None:
            os.environ["LINUX_PACKAGE_SIGNING_KEY"] = previous_signing_key


def _run_rehearsal_with_prefix(work: Path, r2_origin: str | None, storage_prefix: str):
    architecture = platform.machine()
    catalog = ephemeral(work / "key")
    wrong = ephemeral(work / "wrong")
    original_catalog = catalog
    rotation = ephemeral(work / "rotation")
    trust = json.loads(rotation.read_text())
    trust["signing_generation"] = trust["generations"][0]["generation"] = 2
    rotation.write_text(json.dumps(trust))
    results = []
    active = None
    retained = None
    remote_active = None
    for version in ["0.0.1", "0.0.2", "0.0.3"]:
        catalog = rotation if version == "0.0.3" else original_catalog
        operation = "rotate" if version == "0.0.3" else "publish"
        source = work / version
        source.mkdir()
        (source / "PKGBUILD").write_text(f"""pkgname={PACKAGE}
pkgver={version}
pkgrel=1
pkgdesc='Disposable repository fixture'
arch=('{architecture}')
license=('MIT')
options=('!debug' '!strip')
package() {{
  install -d "$pkgdir/usr/share/{PACKAGE}"
  printf '%s\\n' '{version}' > "$pkgdir/usr/share/{PACKAGE}/value"
}}
""")
        subprocess.run(["makepkg", "--nodeps", "--noconfirm", "--cleanbuild", "--force", "--nosign"],
                       cwd=source, check=True)
        packages = list(source.glob("*.pkg.tar.zst"))
        if len(packages) != 1:
            raise ValueError("native fixture construction is ambiguous")
        package = packages[0]
        manifest = PacmanSelection(format_version=1, source_commit="f" * 40, version=version,
                    architecture=architecture, packages=[PackageInput(file=package.name,
                    sha256=digest(package), native_version=version + "-1")])
        destination = work / ("repository-" + version)
        receipt = assemble(manifest, source, destination, "preview", catalog,
                           catalog.parent / "rehearsal-secret.asc", True, PACKAGE)
        admit(receipt, destination, catalog, True)
        rejected(lambda: admit(receipt, destination, wrong, True))
        rejected(lambda: admit(receipt, destination, catalog))
        rejected(lambda: admit({**receipt, "channel": "stable"}, destination, catalog, True))
        selected = destination / package.name
        raw = selected.read_bytes()
        selected.write_bytes(raw + b"changed")
        rejected(lambda: admit(receipt, destination, catalog, True))
        selected.write_bytes(raw)
        absent = selected.with_name(".withheld-" + selected.name)
        selected.rename(absent)
        rejected(lambda: admit(receipt, destination, catalog, True))
        absent.rename(selected)
        admit(receipt, destination, catalog, True)
        origin = work / "origin"
        channel = origin / "channels/pacman/preview" / architecture
        if retained is not None and version == "0.0.2":
            # The package manager must refuse a detached signature for another database.
            alias = channel / (receipt["repository"] + ".db.sig")
            previous_signature = alias.read_bytes()
            replace(alias, (destination / alias.name).read_bytes())
            mismatched_root = work / "mismatched-root"
            try:
                install(destination / package.name, mismatched_root, catalog, PACKAGE, channel)
            except PacmanCommandFailure as exc:
                if exc.root != mismatched_root:
                    raise ValueError(f"pacman failure occurred on unexpected root: {exc.root}") from exc
                _assert_no_installed_effect(mismatched_root, PACKAGE)
            else:
                raise ValueError("pacman accepted a database/signature mismatch")
            finally:
                replace(alias, previous_signature)
            # Matched positive control on the same isolated root and unchanged repository generation:
            # restoring only the valid detached signature must allow installation to succeed.
            install(destination / package.name, mismatched_root, catalog, PACKAGE, channel)
            if (mismatched_root / "usr/share" / PACKAGE / "value").read_text() != retained[0]["version"] + "\n":
                raise ValueError("matched positive control after restoring database signature did not install")
        if operation == "rotate":
            rejected(lambda: publish(receipt, destination, origin, "https://repository.example.invalid", catalog, active, True))
        selected = publish(receipt, destination, origin, "https://repository.example.invalid", catalog, active, True, operation)
        rejected(lambda: publish(receipt, destination, origin, "https://repository.example.invalid", catalog, "0" * 64, True))
        if retained is None:
            retained = receipt, destination
        active = selected["generation"]
        if operation == "rotate":
            wrong_successor_root = work / "wrong-successor-root"
            try:
                install(destination / package.name, wrong_successor_root, original_catalog, PACKAGE, channel)
            except PacmanCommandFailure as exc:
                if exc.root != wrong_successor_root:
                    raise ValueError(f"pacman failure occurred on unexpected root: {exc.root}") from exc
                _assert_no_installed_effect(wrong_successor_root, PACKAGE)
            else:
                raise ValueError("pacman accepted an unavailable successor signing key")
            # Matched positive control on the same isolated root and unchanged repository generation:
            # switching only to the rotated trust catalog must allow installation to succeed.
            install(destination / package.name, wrong_successor_root, catalog, PACKAGE, channel)
            if (wrong_successor_root / "usr/share" / PACKAGE / "value").read_text() != version + "\n":
                raise ValueError("matched positive control with rotated signing catalog did not install")
        install(destination / package.name, work / "native-root", catalog, PACKAGE, channel)
        if (work / "native-root/usr/share" / PACKAGE / "value").read_text() != version + "\n":
            raise ValueError("native pacman upgrade did not install the selected payload")
        if version == "0.0.2":
            old_receipt, old_directory = retained
            restored = publish(old_receipt, old_directory, origin, "https://repository.example.invalid", original_catalog,
                               active, True, "withdraw")
            if (work / "native-root/usr/share" / PACKAGE / "value").read_text() != version + "\n":
                raise ValueError("repository withdrawal changed an installed fixture")
            active = restored["generation"]
            rejected(lambda: publish(receipt, destination, origin, "https://repository.example.invalid", catalog, active, True))
        if r2_origin is not None:
            if remote_active is None:
                warm_absence(r2_origin + "/" + storage_prefix + "/channels/pacman/preview/" + architecture + "/" + receipt["repository"] + ".db")
            remote_channel = r2_origin + "/" + storage_prefix + "/channels/pacman/preview/" + architecture
            if version == "0.0.2":
                signature = receipt["repository"] + ".db.sig"
                key = storage_prefix + "/channels/pacman/preview/" + architecture + "/" + signature
                put(key, destination / signature, True)
                public_bytes(remote_channel + "/" + signature, destination / signature, True)
                r2_mismatched_root = work / "r2-mismatched-root"
                try:
                    install(destination / package.name, r2_mismatched_root, catalog, PACKAGE, remote_channel)
                except PacmanCommandFailure as exc:
                    if exc.root != r2_mismatched_root:
                        raise ValueError(f"R2 pacman failure occurred on unexpected root: {exc.root}") from exc
                    _assert_no_installed_effect(r2_mismatched_root, PACKAGE)
                else:
                    raise ValueError("R2 pacman accepted a database/signature mismatch")
                finally:
                    old_signature = retained[1] / signature
                    put(key, old_signature, True)
                    public_bytes(remote_channel + "/" + signature, old_signature, True)
                # Matched positive control on the same isolated R2 root and unchanged repository generation:
                # restoring only the valid detached signature must allow installation to succeed.
                install(destination / package.name, r2_mismatched_root, catalog, PACKAGE, remote_channel)
                if (r2_mismatched_root / "usr/share" / PACKAGE / "value").read_text() != retained[0]["version"] + "\n":
                    raise ValueError("matched R2 positive control after restoring database signature did not install")
            staged = publish_r2(receipt, destination, catalog, storage_prefix, r2_origin, remote_active, True, operation, "stage")
            if remote_active is None:
                package_row = receipt["packages"][0]
                key = storage_prefix + "/generations/" + staged["generation"] + "/" + package_row["file"]
                tamper_fixture_object(key, destination / package_row["file"], work / "tampered-object")
                try:
                    publish_r2(receipt, destination, catalog, storage_prefix, r2_origin, None, True)
                except ImmutableObjectConflict as exc:
                    if exc.key != key:
                        raise ValueError(f"R2 immutable conflict occurred on unexpected key: {exc.key}") from exc
                else:
                    raise ValueError("R2 admitted a tampered pacman package object")
                finally:
                    delete_fixture_object(key)
            remote = publish_r2(receipt, destination, catalog, storage_prefix, r2_origin, remote_active, True, operation)
            rejected(lambda: publish_r2(receipt, destination, catalog, storage_prefix, r2_origin, "0" * 64, True, operation))
            install(destination / package.name, work / "r2-root", catalog, PACKAGE, remote_channel)
            if (work / "r2-root/usr/share" / PACKAGE / "value").read_text() != version + "\n":
                raise ValueError("R2 pacman upgrade did not install the selected payload")
            if version == "0.0.2":
                old_receipt, old_directory = retained
                recovered = publish_r2(old_receipt, old_directory, original_catalog, storage_prefix, r2_origin,
                                       remote["generation"], True, "withdraw")
                remote_active = recovered["generation"]
                rejected(lambda: publish_r2(receipt, destination, catalog, storage_prefix, r2_origin, remote_active, True))
            else:
                remote_active = remote["generation"]
        if version == "0.0.3":
            old_receipt, old_directory = retained
            publish(old_receipt, old_directory, origin, "https://repository.example.invalid", original_catalog,
                    active, True, "recover")
            install(destination / package.name, work / "native-root", original_catalog, PACKAGE, channel)
            if (work / "native-root/usr/share" / PACKAGE / "value").read_text() != version + "\n":
                raise ValueError("repository recovery changed the installed version")
            if r2_origin is not None:
                publish_r2(old_receipt, old_directory, original_catalog, storage_prefix, r2_origin,
                           remote_active, True, "recover")
                install(destination / package.name, work / "r2-root", original_catalog, PACKAGE, remote_channel)
                if (work / "r2-root/usr/share" / PACKAGE / "value").read_text() != version + "\n":
                    raise ValueError("R2 repository recovery changed the installed package")
        results.append({"version": version, "objects": len(receipt["objects"])})
    return RepositoryRehearsal(format_version=1, rehearsal=True, application_qualified=False,
            architecture=platform.machine(), published=False, isolated_r2_published=r2_origin is not None,
            storage_prefix=storage_prefix if r2_origin is not None else None, generations=results,
            cases=["native-makepkg", "signed-database-and-files", "embedded-package-signature",
                      "wrong-key", "production-refuses-fixture", "changed-package", "missing-object",
                      "channel-mismatch", "retained-generations", "native-repository-Syu-upgrade",
                      "actual-pacman-file-ownership",
                      "pacman-database-signature-mismatch-refused", "stale-publisher-refused",
                      "retained-repository-recovery", "withdrawal-preserves-installed-package",
                      "explicit-key-rotation", "installed-successor-key-refusal", "withdrawn-reoffer-refused"]
                     + (["r2-pacman-Syu-installed-upgrade", "r2-recovery-preserves-installed-package",
                         "r2-database-signature-mismatch-refused", "r2-stale-publisher-refused"]
                        if r2_origin is not None else []))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=["fixtures", "r2"])
    parser.add_argument("--receipt", type=Path, required=True)
    args = parser.parse_args()
    try:
        r2_origin = rehearsal_environment() if args.mode == "r2" else None
        with tempfile.TemporaryDirectory(prefix="paintedwolf-pacman-rehearsal-") as temporary:
            result = rehearse(Path(temporary), r2_origin)
        if r2_origin is not None:
            result["cases"] += ["r2-negative-cache-recovery", "r2-staged-publication-resume",
                                "r2-tampered-object-refused", "r2-missing-object-restored"]
        root = Path(__file__).resolve().parents[2]
        if (root / ".git").exists():
            result["verification_source_commit"] = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=root, text=True).strip()
            result["verification_source_tree"] = subprocess.check_output(["git", "rev-parse", "HEAD^{tree}"], cwd=root, text=True).strip()
            result["verification_source_dirty"] = bool(subprocess.check_output(["git", "status", "--porcelain"], cwd=root))
        args.receipt.parent.mkdir(parents=True, exist_ok=True)
        args.receipt.write_text(json.dumps(result, indent=2) + "\n")
        print(f"Pacman repository rehearsal passed: {args.receipt}")
    except (OSError, ValueError, KeyError, subprocess.SubprocessError) as exc:
        parser.exit(1, f"Pacman repository rehearsal failed: {exc}\n")


if __name__ == "__main__":
    main()
