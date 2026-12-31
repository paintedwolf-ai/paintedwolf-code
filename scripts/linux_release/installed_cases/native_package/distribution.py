"""Exercise Linux distribution and update lifecycle cases via disposable signed repository fixtures.

Per Decision 081, repository-format and package-manager cases credit a pass only when the
intended refusal reason is distinguished from unrelated errors and verified against the
actual package manager. Application-level upgrade, rollback, and source-build fallback cases
that require real previous + candidate Painted Wolf Code packages remain CaseUnavailable
(unverified) rather than crediting synthetic proxies.
"""
from __future__ import annotations

from contextlib import nullcontext
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import tempfile

from ...native_package_records import PackageIdentity, package_manifest
from ...rpm_build import prepare_tree
from ...native_repositories import assemble as assemble_native
from ...openpgp import ephemeral, keyring, run as gpg_run, selection
from ...pacman_publication import configuration as pacman_configuration, publish as publish_pacman
from ...pacman_repository import assemble as assemble_pacman
from ...pacman_validation import admit as admit_pacman
from ...repository_installation import PackageManagerRefusal, apt as install_apt, dnf as install_dnf, restore_owner, serve
from scripts.release_assembly.refusal import require_refusal
from ...repository_remote import install as install_pacman
from ...repository_setup import build as build_setup
from ...repository_setup_admission import admit_setup
from ...repository_setup_rehearsal import rehearse_upgrade as rehearse_setup_upgrade, setup_authority, verify_setup
from ...repository_transaction import configuration as native_configuration, publish as publish_native
from ...repository_validation import admit as admit_native
from ...signing import digest
from ..development.nix_source_owner import observation as nix_source_build
from .native import command, current_package, owner_commands
from .. import update_source_panel
from ..products import require_owned_guest
from ...support_matrix import native_dispatch
from ..records import CaseFailed, CaseUnavailable, retain

PACKAGE = "paintedwolf-repository-fixture"
ORIGIN_PLACEHOLDER = "https://repository.example.invalid"

DISTRIBUTION_CASES = frozenset({
    "signature-and-tamper-refusal",
    "interrupted-publication",
    "rotation-and-withdrawal",
    "installation-owner-source-build-fallback",
})
UPDATE_CASES = frozenset({
    "source-and-channel-identity",
    "running-app-upgrade",
    "interrupted-upgrade",
    "holds-stale-and-unavailable-source",
    "newer-data-rollback-refusal",
})
CASES = frozenset({("distribution", case) for case in DISTRIBUTION_CASES}
                  | {("updates", case) for case in UPDATE_CASES})

# Specific stderr/diagnostic tokens distinguishing intended package-manager refusals
# from unrelated setup, missing-binary, or environment errors.
SIGNATURE_REFUSAL_TOKENS = (
    "no_pubkey", "bad signature", "gpg", "signature", "public key", "not signed",
    "key is not installed", "invalid or corrupted", "could not be verified", "untrusted",
)
TAMPER_REFUSAL_TOKENS = (
    "hash sum mismatch", "checksum", "digest", "corrupted",
    "does not match", "size mismatch", "file has unexpected size",
    "unexpected size", "bad payload", "failed to verify",
)
UNAVAILABLE_REFUSAL_TOKENS = (
    "failed to fetch", "could not connect", "connection refused", "cannot download",
    "unable to connect", "couldn't connect", "failed retrieving", "no such file",
    "failed to synchronize", "cannot prepare internal mirrorlist",
    "cannot download repomd", "failed to download metadata",
)


def _require_tools(family: str) -> None:
    required_tools = native_dispatch(
        deb=("gpg", "gpgv", "gpgconf", "dpkg-deb", "dpkg-query", "apt-ftparchive", "apt-get", "openssl", "sudo"),
        rpm=("gpg", "gpgv", "gpgconf", "rpm", "rpmkeys", "rpmsign", "rpmbuild", "createrepo_c", "dnf", "openssl", "sudo"),
        pacman=("gpg", "gpgv", "gpgconf", "makepkg", "pacman", "repo-add", "sudo"),
    )
    if family not in required_tools:
        raise CaseUnavailable(f"unsupported native package family: {family}")
    missing = [tool for tool in required_tools[family] if shutil.which(tool) is None]
    if missing:
        raise CaseUnavailable("missing required repository tools: " + ", ".join(missing))


def _require_value_error(action, label: str) -> str:
    """Require an explicit ValueError refusal (never OSError/FileNotFoundError/tool crash)."""
    try:
        action()
    except ValueError as error:
        return str(error)
    raise CaseFailed(f"expected refusal ({label}) was unexpectedly admitted")


def _require_pkgmgr_refusal(action, expected_tokens: tuple[str, ...], label: str) -> dict:
    """Require a CalledProcessError whose diagnostic output matches the intended refusal class."""
    try:
        action()
    except subprocess.CalledProcessError as error:
        raw_err = error.stderr or b""
        raw_out = error.output or b""
        text = (raw_err.decode("utf-8", errors="replace") if isinstance(raw_err, bytes) else str(raw_err)) + "\n" + (
            raw_out.decode("utf-8", errors="replace") if isinstance(raw_out, bytes) else str(raw_out)
        )
        lower = text.lower()
        if not any(token in lower for token in expected_tokens):
            raise CaseFailed(
                f"package manager failed during {label} without an expected refusal diagnostic "
                f"(exit={error.returncode}): {text.strip()[:600]}",
            ) from error
        return {"exit_code": error.returncode, "matched_refusal": True}
    raise CaseFailed(f"package manager unexpectedly admitted {label}")


def _native_architecture(family: str) -> str:
    machine = platform.machine()
    if machine not in {"x86_64", "aarch64"}:
        raise CaseUnavailable("native repository lifecycle cases require Linux amd64 or arm64")
    if family == "pacman":
        return machine
    return {"x86_64": "amd64", "aarch64": "arm64"}[machine]


def _build_fixture(family: str, work: Path, version: str) -> tuple[Path, str, str]:
    arch = _native_architecture(family)
    native_version = version + "-1"
    work.mkdir(parents=True, exist_ok=True)
    if family == "deb":
        debroot = work / "deb-root"
        (debroot / "DEBIAN").mkdir(parents=True)
        (debroot / "DEBIAN/control").write_text(
            f"Package: {PACKAGE}\nVersion: {native_version}\nArchitecture: {arch}\n"
            "Maintainer: Painted Wolf Code\n"
            "Description: Disposable repository fixture, not an application candidate\n",
            encoding="utf-8",
        )
        payload = debroot / "usr/share" / PACKAGE
        payload.mkdir(parents=True)
        (payload / "value").write_text(version + "\n", encoding="utf-8")
        deb = work / f"{PACKAGE}_{native_version}_{arch}.deb"
        subprocess.run(["dpkg-deb", "--build", "--root-owner-group", str(debroot), str(deb)],
                       check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
        return deb, arch, native_version
    if family == "rpm":
        machine = platform.machine()
        top = work / "rpmbuild"
        prepare_tree(top)
        spec = top / "SPECS/fixture.spec"
        spec.write_text(
            f"Name: {PACKAGE}\nVersion: {version}\nRelease: 1\nSummary: Disposable repository fixture\n"
            f"License: MIT\nBuildArch: {machine}\n%description\nDisposable repository fixture.\n"
            f"%install\nmkdir -p %{{buildroot}}/usr/share/{PACKAGE}\n"
            f"printf '{version}\\n' > %{{buildroot}}/usr/share/{PACKAGE}/value\n"
            f"%files\n/usr/share/{PACKAGE}/value\n",
            encoding="utf-8",
        )
        subprocess.run(["rpmbuild", "--define", f"_topdir {top}", "-bb", str(spec)],
                       check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
        built = list((top / "RPMS").rglob("*.rpm"))
        if len(built) != 1:
            raise ValueError("native RPM fixture construction is ambiguous")
        return built[0], arch, native_version
    (work / "PKGBUILD").write_text(
        f"pkgname={PACKAGE}\npkgver={version}\npkgrel=1\npkgdesc='Disposable repository fixture'\n"
        f"arch=('{arch}')\nlicense=('MIT')\noptions=('!debug' '!strip')\n"
        f"package() {{\n  install -d \"$pkgdir/usr/share/{PACKAGE}\"\n"
        f"  printf '%s\\n' '{version}' > \"$pkgdir/usr/share/{PACKAGE}/value\"\n}}\n",
        encoding="utf-8",
    )
    subprocess.run(["makepkg", "--nodeps", "--noconfirm", "--cleanbuild", "--force", "--nosign"],
                   cwd=work, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
    built = list(work.glob("*.pkg.tar.zst"))
    if len(built) != 1:
        raise ValueError("native pacman fixture construction is ambiguous")
    return built[0], arch, native_version


def _assemble(family: str, source: Path, arch: str, version: str, native_version: str,
              destination: Path, catalog: Path, channel: str = "preview") -> dict:
    private = catalog.parent / "rehearsal-secret.asc"
    row = PackageIdentity(file=source.name, sha256=digest(source), architecture=arch, native_version=native_version)
    manifest = package_manifest("f" * 40, version, [row])
    if family == "pacman":
        manifest["architecture"] = arch
        return assemble_pacman(manifest, source.parent, destination, channel, catalog, private, True, PACKAGE)
    return assemble_native(family, manifest, source.parent, destination, channel, catalog, private, True, PACKAGE)


def _admit(family: str, receipt: dict, destination: Path, catalog: Path, rehearsal: bool = True) -> None:
    if family == "pacman":
        admit_pacman(receipt, destination, catalog, rehearsal)
    else:
        admit_native(receipt, destination, catalog, rehearsal)


def _publish(family: str, receipt: dict, destination: Path, store: Path, origin: str,
             catalog: Path, previous: str | None, operation: str = "publish") -> dict:
    if family == "pacman":
        return publish_pacman(receipt, destination, store, origin, catalog, previous, True, operation)
    return publish_native(receipt, destination, store, origin, catalog, previous, True, operation)


def _channel_uri(family: str, origin: str, store: Path, arch: str) -> str | Path:
    if family == "deb":
        return origin + "/channels/deb/preview"
    if family == "rpm":
        return origin + "/channels/rpm/preview/mirrorlist"
    return store / "channels/pacman/preview" / arch


def _served_package_path(family: str, store: Path, generation: str, arch: str, pkg_rel: str) -> Path:
    """Return the exact package file path that the native package manager actually fetches."""
    if family == "deb":
        return store / "channels" / "deb" / "preview" / pkg_rel
    if family == "rpm":
        return store / "generations" / generation / pkg_rel
    return store / "channels" / "pacman" / "preview" / arch / Path(pkg_rel).name


def _install(family: str, root: Path, uri: str | Path, certificate: Path | None,
             catalog: Path, version: str, package_path: Path | None = None) -> None:
    if family == "deb":
        install_apt(root, str(uri), certificate, catalog, PACKAGE, version)
    elif family == "rpm":
        install_dnf(root, str(uri), certificate, catalog, PACKAGE, version)
    else:
        if package_path is None:
            raise ValueError("pacman installation requires the selected package path")
        install_pacman(package_path, root, catalog, PACKAGE, uri)


def _installed_payload(root: Path) -> str:
    return (root / "usr/share" / PACKAGE / "value").read_text(encoding="utf-8").strip()


def _pacman_client_hold(root: Path, channel: Path, catalog: Path) -> bool:
    """Exercise a real client-side pacman IgnorePkg hold against an isolated pacman root."""
    selected, public = selection(catalog, True)
    conf = root / "pacman-hold.conf"
    dbpath = root / "db"
    cachedir = root / "cache"
    hookdir = root / "hooks"
    for directory in (dbpath, cachedir, hookdir):
        directory.mkdir(parents=True, exist_ok=True)
    conf.write_text(
        f"[options]\nArchitecture = {platform.machine()}\n"
        f"SigLevel = Required DatabaseRequired\nLocalFileSigLevel = Required\n"
        f"IgnorePkg = {PACKAGE}\n\n"
        f"[painted-wolf-code-preview]\nServer = {channel.as_uri()}\n",
        encoding="utf-8",
    )
    with keyring(public, selected["fingerprint"]) as home:
        gpg_run(["gpg", "--batch", "--import-ownertrust"], home,
                (selected["fingerprint"] + ":6:\n").encode())
        gpg_run(["gpg", "--batch", "--check-trustdb"], home)
        try:
            subprocess.run(
                ["sudo", "-n", "pacman", "--config", str(conf), "--root", str(root),
                 "--dbpath", str(dbpath), "--cachedir", str(cachedir),
                 "--hookdir", str(hookdir), "--gpgdir", str(home),
                 "--logfile", str(root / "pacman-hold.log"),
                 "-Syu", "--noconfirm"],
                check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            )
        finally:
            restore_owner(root)
    return _installed_payload(root) == "0.0.1"


def _case_signature_and_tamper_refusal(family: str, work: Path) -> dict:
    catalog = ephemeral(work / "key")
    wrong = ephemeral(work / "wrong-key")
    store = work / "origin"
    ctx = serve(work) if family in {"deb", "rpm"} else nullcontext((ORIGIN_PLACEHOLDER, None))
    with ctx as (origin, certificate):
        store.mkdir(exist_ok=True)
        source, arch, native_version = _build_fixture(family, work / "0.0.1", "0.0.1")
        destination = work / "repo-0.0.1"
        receipt = _assemble(family, source, arch, "0.0.1", native_version, destination, catalog)
        _admit(family, receipt, destination, catalog, True)
        wrong_key_admit = _require_value_error(
            lambda: _admit(family, receipt, destination, wrong, True), "wrong-key admission",
        )
        production_refused = _require_value_error(
            lambda: _admit(family, receipt, destination, catalog, False), "production-trust rehearsal fixture",
        )
        package = destination / receipt["packages"][0]["file"]
        original = package.read_bytes()
        package.write_bytes(original + b"tampered")
        tampered_admit = _require_value_error(
            lambda: _admit(family, receipt, destination, catalog, True), "tampered package admission",
        )
        package.write_bytes(original)
        withheld = package.with_name(".withheld-" + package.name)
        package.rename(withheld)
        missing_admit = _require_value_error(
            lambda: _admit(family, receipt, destination, catalog, True), "missing object admission",
        )
        withheld.rename(package)
        _admit(family, receipt, destination, catalog, True)
        pub = _publish(family, receipt, destination, store, origin, catalog, None)
        uri = _channel_uri(family, origin, store, arch)
        pkg_rel = receipt["packages"][0]["file"]
        # Positive control: authentic signed repository installs cleanly via real package manager.
        valid_root = work / "valid-root"
        _install(family, valid_root, uri, certificate, catalog, "0.0.1", package)
        if _installed_payload(valid_root) != "0.0.1":
            raise CaseFailed("authentic signed repository did not install 0.0.1 payload")
        # Real package manager must refuse the repository under a wrong key.
        if family in {"deb", "rpm"}:
            detail = require_refusal(
                lambda: _install(family, work / "wrong-key-root", uri, certificate, wrong, "0.0.1", package),
                label="wrong-key package-manager install",
                expected="signature_refused",
                caught=(PackageManagerRefusal,),
            )
            wrong_key_pkgmgr = {"matched_refusal": True, "reason": "signature_refused", "detail": detail}
        else:
            wrong_key_pkgmgr = _require_pkgmgr_refusal(
                lambda: _install(family, work / "wrong-key-root", uri, certificate, wrong, "0.0.1", package),
                SIGNATURE_REFUSAL_TOKENS,
                "wrong-key package-manager install",
            )
        # Real package manager must refuse a tampered served package object.
        served_pkg = _served_package_path(family, store, pub["generation"], arch, pkg_rel)
        if not served_pkg.is_file():
            raise CaseFailed(f"served package path missing before tamper test: {served_pkg}")
        served_original = served_pkg.read_bytes()
        # Flip the final byte in-place (preserving length) so package managers perform
        # full cryptographic digest verification rather than short-circuiting on size.
        served_pkg.write_bytes(served_original[:-1] + bytes([served_original[-1] ^ 0xFF]))
        try:
            tampered_pkgmgr = _require_pkgmgr_refusal(
                lambda: _install(family, work / "tampered-root", uri, certificate, catalog, "0.0.1", served_pkg),
                TAMPER_REFUSAL_TOKENS,
                "tampered package-manager install",
            )
        finally:
            served_pkg.write_bytes(served_original)
        return {
            "installation": family,
            "scope": "repository-admission-and-native-package-manager-signature-tamper-refusal",
            "admitted_valid": True,
            "valid_installed_version": "0.0.1",
            "wrong_key_admit_refusal": wrong_key_admit,
            "production_refused_fixture": production_refused,
            "tampered_package_admit_refusal": tampered_admit,
            "missing_object_admit_refusal": missing_admit,
            "wrong_key_pkgmgr_refusal": wrong_key_pkgmgr,
            "tampered_pkgmgr_refusal": tampered_pkgmgr,
        }


def _case_interrupted_publication(family: str, work: Path) -> dict:
    from unittest.mock import patch
    from ... import pacman_publication, repository_transaction

    catalog = ephemeral(work / "key")
    store = work / "origin"
    ctx = serve(work) if family in {"deb", "rpm"} else nullcontext((ORIGIN_PLACEHOLDER, None))
    with ctx as (origin, certificate):
        store.mkdir(exist_ok=True)
        src1, arch, ver1 = _build_fixture(family, work / "0.0.1", "0.0.1")
        dst1 = work / "repo-0.0.1"
        rec1 = _assemble(family, src1, arch, "0.0.1", ver1, dst1, catalog)
        pub1 = _publish(family, rec1, dst1, store, origin, catalog, None)
        src2, _, ver2 = _build_fixture(family, work / "0.0.2", "0.0.2")
        dst2 = work / "repo-0.0.2"
        rec2 = _assemble(family, src2, arch, "0.0.2", ver2, dst2, catalog)
        stale_reason = _require_value_error(
            lambda: _publish(family, rec2, dst2, store, origin, catalog, "0" * 64), "stale activation",
        )

        # Interrupt publication between channel activation and current.json pointer update.
        pub_mod = pacman_publication if family == "pacman" else repository_transaction
        real_replace = pub_mod.replace
        interrupted = False

        def interrupting_replace(target: Path, payload: bytes) -> None:
            nonlocal interrupted
            if target.name == "current.json" and not interrupted:
                interrupted = True
                raise OSError("simulated-interruption-between-activation-and-pointer")
            real_replace(target, payload)

        with patch.object(pub_mod, "replace", side_effect=interrupting_replace):
            try:
                _publish(family, rec2, dst2, store, origin, catalog, pub1["generation"])
            except OSError as exc:
                if "simulated-interruption-between-activation-and-pointer" not in str(exc):
                    raise
            else:
                raise CaseFailed("interrupted publication completed without interrupting pointer update")
        if not interrupted:
            raise CaseFailed("interrupted publication never reached pointer replacement")

        pointer_path = (
            store / "channels/pacman/preview" / arch / "current.json"
            if family == "pacman"
            else store / "channels" / family / "preview/current.json"
        )
        pointer_after_interrupt = json.loads(pointer_path.read_text(encoding="utf-8"))
        if pointer_after_interrupt["generation"] != pub1["generation"]:
            raise CaseFailed("interrupted publication mutated current.json pointer before interruption")

        resumed_after_interrupt = _publish(family, rec2, dst2, store, origin, catalog, pub1["generation"])
        recovered = _publish(family, rec1, dst1, store, origin, catalog, resumed_after_interrupt["generation"], "recover")
        resumed = _publish(family, rec2, dst2, store, origin, catalog, recovered["generation"])
        uri = _channel_uri(family, origin, store, arch)
        root = work / "install-root"
        _install(family, root, uri, certificate, catalog, "0.0.2", dst2 / rec2["packages"][0]["file"])
        installed = _installed_payload(root)
        if installed != "0.0.2":
            raise CaseFailed(f"resumed publication installed unexpected payload: {installed}")
        return {
            "installation": family,
            "scope": "repository-interrupted-publication-recovery-and-native-install",
            "stale_activation_refusal": stale_reason,
            "interrupted_before_pointer_change": True,
            "pointer_preserved_generation": pointer_after_interrupt["generation"],
            "recovered_generation": recovered["generation"],
            "resumed_generation": resumed["generation"],
            "installed_version": installed,
        }


def _case_rotation_and_withdrawal(family: str, work: Path) -> dict:
    catalog = ephemeral(work / "key")
    rotation = ephemeral(work / "rotation-key")
    trust = json.loads(rotation.read_text(encoding="utf-8"))
    trust["signing_generation"] = trust["generations"][0]["generation"] = 2
    rotation.write_text(json.dumps(trust), encoding="utf-8")
    store = work / "origin"
    ctx = serve(work) if family in {"deb", "rpm"} else nullcontext((ORIGIN_PLACEHOLDER, None))
    with ctx as (origin, certificate):
        store.mkdir(exist_ok=True)
        src1, arch, ver1 = _build_fixture(family, work / "0.0.1", "0.0.1")
        dst1 = work / "repo-0.0.1"
        rec1 = _assemble(family, src1, arch, "0.0.1", ver1, dst1, catalog)
        pub1 = _publish(family, rec1, dst1, store, origin, catalog, None)
        src2, _, ver2 = _build_fixture(family, work / "0.0.2", "0.0.2")
        dst2 = work / "repo-0.0.2"
        rec2 = _assemble(family, src2, arch, "0.0.2", ver2, dst2, catalog)
        pub2 = _publish(family, rec2, dst2, store, origin, catalog, pub1["generation"])
        withdrawn = _publish(family, rec1, dst1, store, origin, catalog, pub2["generation"], "withdraw")
        reoffer_reason = _require_value_error(
            lambda: _publish(family, rec2, dst2, store, origin, catalog, withdrawn["generation"]),
            "withdrawn generation reoffer",
        )
        src3, _, ver3 = _build_fixture(family, work / "0.0.3", "0.0.3")
        dst3 = work / "repo-0.0.3"
        rec3 = _assemble(family, src3, arch, "0.0.3", ver3, dst3, rotation)
        setup_upgraded = False
        if family in {"deb", "rpm"}:
            prev_setup = work / "repo-0.0.3-prev-key"
            prev_rec = _assemble(family, src3, arch, "0.0.3", ver3, prev_setup, catalog)
            rehearse_setup_upgrade(work, (prev_rec, prev_setup), (rec3, dst3), catalog, rotation, origin)
            setup_upgraded = True
        unexplicit_rotate_reason = _require_value_error(
            lambda: _publish(family, rec3, dst3, store, origin, rotation, withdrawn["generation"]),
            "unexplicit signing key rotation",
        )
        rotated = _publish(family, rec3, dst3, store, origin, rotation, withdrawn["generation"], "rotate")
        uri = _channel_uri(family, origin, store, arch)
        pkg3 = dst3 / rec3["packages"][0]["file"]
        _install(family, work / "rotated-root", uri, certificate, rotation, "0.0.3", pkg3)
        rotated_version = _installed_payload(work / "rotated-root")
        if rotated_version != "0.0.3":
            raise CaseFailed(f"rotated key install produced unexpected payload: {rotated_version}")
        old_key_refusal = _require_pkgmgr_refusal(
            lambda: _install(family, work / "old-key-root", uri, certificate, catalog, "0.0.3", pkg3),
            SIGNATURE_REFUSAL_TOKENS,
            "old-key install after signing rotation",
        )
        return {
            "installation": family,
            "scope": "repository-withdrawal-and-signing-key-rotation",
            "withdrawn_generation": withdrawn["generation"],
            "withdrawn_reoffer_refusal": reoffer_reason,
            "unexplicit_rotation_refusal": unexplicit_rotate_reason,
            "rotated_generation": rotated["generation"],
            "old_key_refusal_after_rotation": old_key_refusal,
            "setup_trust_upgraded": setup_upgraded,
            "rotated_installed_version": rotated_version,
        }


def _case_installation_owner_source_build_fallback(binding: dict, family: str) -> dict:
    # Verify real installed ownership first so an ownership defect fails closed as CaseFailed.
    package = current_package(binding)
    query, header = owner_commands(family, package, binding["launcher"]["path"])
    q_code, q_out, _ = command(query)
    if q_code:
        raise CaseUnavailable("public launcher has no native package owner")
    owner = q_out.decode("utf-8", errors="strict").strip()
    if family == "deb":
        suffix = ": " + binding["launcher"]["path"]
        if not owner.endswith(suffix) or "\n" in owner:
            raise CaseFailed("public launcher has ambiguous native ownership")
        owner = owner[:-len(suffix)].split(":", 1)[0]
    h_code, h_out, _ = command(header)
    selected_owner = h_out.decode("utf-8", errors="strict").strip()
    if h_code or owner != "painted-wolf-code" or owner != selected_owner:
        raise CaseFailed("selected final package differs from installed launcher owner")
    return {"installation": family, "package_owner": owner, "nix_source_build": nix_source_build(binding)}


def _case_source_and_channel_identity(binding: dict, family: str, work: Path) -> dict:
    catalog = ephemeral(work / "key")
    private = catalog.parent / "rehearsal-secret.asc"
    entry, _ = selection(catalog, True)
    src1, arch, ver1 = _build_fixture(family, work / "0.0.1", "0.0.1")
    dst1 = work / "repo-0.0.1"
    rec1 = _assemble(family, src1, arch, "0.0.1", ver1, dst1, catalog, channel="preview")
    wrong_channel_reason = _require_value_error(
        lambda: _admit(family, {**rec1, "channel": "stable"}, dst1, catalog, True), "wrong channel admission",
    )
    if family in {"deb", "rpm"}:
        config_text = native_configuration(rec1, ORIGIN_PLACEHOLDER, entry["fingerprint"])
        setup_dir = work / "setup-identity"
        authority = setup_authority(rec1, entry, ORIGIN_PLACEHOLDER)
        setup_rec = build_setup(rec1, dst1, catalog, setup_dir, ORIGIN_PLACEHOLDER, private, True)
        artifact = verify_setup(setup_dir, catalog, authority, setup_rec)
        wrong_origin_reason = _require_value_error(
            lambda: admit_setup(artifact, setup_dir / "SHA256SUMS", setup_dir / "SHA256SUMS.asc", catalog,
                                **{**authority, "base_url": "https://wrong.invalid"}, rehearsal=True),
            "wrong origin setup admission",
        )
        wrong_fp_reason = _require_value_error(
            lambda: admit_setup(artifact, setup_dir / "SHA256SUMS", setup_dir / "SHA256SUMS.asc", catalog,
                                **{**authority, "key_fingerprint": "0" * 40}, rehearsal=True),
            "wrong fingerprint setup admission",
        )
    else:
        config_text = pacman_configuration(rec1, ORIGIN_PLACEHOLDER, entry["fingerprint"])
        wrong_origin_reason = _require_value_error(
            lambda: publish_pacman(rec1, dst1, work / "origin", "http://insecure.invalid", catalog, None, True),
            "insecure pacman origin",
        )
        wrong_fp_reason = _require_value_error(
            lambda: admit_pacman(rec1, dst1, ephemeral(work / "other-key"), True),
            "wrong fingerprint pacman admission",
        )
    if ORIGIN_PLACEHOLDER not in config_text or "preview" not in config_text:
        raise CaseFailed("rendered repository configuration omitted origin or channel identity")
    installed = update_source_panel.observe(binding, rec1["channel"])
    return {"installation": family, "channel": rec1["channel"], "fingerprint": entry["fingerprint"],
            "wrong_channel_refusal": wrong_channel_reason, "wrong_origin_refusal": wrong_origin_reason,
            "wrong_fingerprint_refusal": wrong_fp_reason, **installed}


def _case_holds_stale_and_unavailable_source(family: str, work: Path) -> dict:
    catalog = ephemeral(work / "key")
    store = work / "origin"
    ctx = serve(work) if family in {"deb", "rpm"} else nullcontext((ORIGIN_PLACEHOLDER, None))
    with ctx as (origin, certificate):
        store.mkdir(exist_ok=True)
        src1, arch, ver1 = _build_fixture(family, work / "0.0.1", "0.0.1")
        dst1 = work / "repo-0.0.1"
        rec1 = _assemble(family, src1, arch, "0.0.1", ver1, dst1, catalog)
        pub1 = _publish(family, rec1, dst1, store, origin, catalog, None)
        uri = _channel_uri(family, origin, store, arch)
        root = work / "hold-root"
        _install(family, root, uri, certificate, catalog, "0.0.1", dst1 / rec1["packages"][0]["file"])
        unavailable_uri = ("https://127.0.0.1:1/unavailable" if family in {"deb", "rpm"}
                           else work / "missing-pacman-channel")
        unavailable_refusal = _require_pkgmgr_refusal(
            lambda: _install(family, root, unavailable_uri, certificate, catalog, "0.0.1",
                             dst1 / rec1["packages"][0]["file"]),
            UNAVAILABLE_REFUSAL_TOKENS,
            "unavailable source refresh",
        )
        preserved_after_unavailable = _installed_payload(root)
        if preserved_after_unavailable != "0.0.1":
            raise CaseFailed("unavailable source damaged the installed 0.0.1 payload")
        src2, _, ver2 = _build_fixture(family, work / "0.0.2", "0.0.2")
        dst2 = work / "repo-0.0.2"
        rec2 = _assemble(family, src2, arch, "0.0.2", ver2, dst2, catalog)
        stale_reason = _require_value_error(
            lambda: _publish(family, rec2, dst2, store, origin, catalog, "0" * 64), "stale activation",
        )
        _publish(family, rec2, dst2, store, origin, catalog, pub1["generation"])
        if family == "deb":
            _, public = selection(catalog, True)
            sources_dir = root / "etc/apt/sources.list.d"
            sources_dir.mkdir(parents=True, exist_ok=True)
            (sources_dir / "fixture.sources").write_text(
                f"Types: deb\nURIs: {uri}/\nSuites: preview\nComponents: main\nSigned-By: {public}\n",
                encoding="utf-8",
            )
            lists_dir = root / "var/lib/apt/lists"
            if lists_dir.is_dir():
                for entry in lists_dir.iterdir():
                    if entry.is_file():
                        entry.unlink()
            try:
                subprocess.run(["sudo", "-n", "dpkg", "--admindir=" + str(root / "var/lib/dpkg"), "--set-selections"],
                               input=f"{PACKAGE} hold\n", text=True, check=True)
                subprocess.run(["sudo", "-n", "env", "APT_CONFIG=" + str(root / "apt.conf"),
                                "apt-get", "--assume-yes", "-o", "Acquire::Retries=0",
                                "-o", "APT::Update::Error-Mode=any", "update"],
                               check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
                subprocess.run(["sudo", "-n", "env", "APT_CONFIG=" + str(root / "apt.conf"),
                                "apt-get", "--assume-yes", "upgrade"], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
            finally:
                restore_owner(root)
            hold_preserved = _installed_payload(root) == "0.0.1"
            try:
                subprocess.run(["sudo", "-n", "dpkg", "--admindir=" + str(root / "var/lib/dpkg"), "--set-selections"],
                               input=f"{PACKAGE} install\n", text=True, check=True)
            finally:
                restore_owner(root)
        elif family == "rpm":
            base_conf = (root / "dnf.conf").read_text(encoding="utf-8")
            hold_conf = root / "dnf-hold.conf"
            if "[main]\n" not in base_conf:
                raise CaseFailed("isolated dnf.conf missing [main] section for configured hold")
            hold_conf.write_text(
                base_conf.replace("[main]\n", f"[main]\nexcludepkgs={PACKAGE}\n", 1),
                encoding="utf-8",
            )
            try:
                subprocess.run(["sudo", "-n", "dnf", "--config", str(hold_conf),
                                "--installroot", str(root), "--releasever=0", "--refresh",
                                "--assumeyes", "upgrade"],
                               check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
            finally:
                restore_owner(root)
            hold_preserved = _installed_payload(root) == "0.0.1"
        else:
            hold_preserved = _pacman_client_hold(root, Path(uri), catalog)
        if not hold_preserved:
            raise CaseFailed("client-side package hold did not prevent upgrading past 0.0.1")
        _install(family, root, uri, certificate, catalog, "0.0.2", dst2 / rec2["packages"][0]["file"])
        upgraded = _installed_payload(root)
        if upgraded != "0.0.2":
            raise CaseFailed(f"unhold did not upgrade to 0.0.2 (observed {upgraded})")
        return {
            "installation": family,
            "scope": "client-side-package-hold-stale-and-unavailable-source",
            "unavailable_source_refusal": unavailable_refusal,
            "preserved_after_unavailable": preserved_after_unavailable,
            "stale_activation_refusal": stale_reason,
            "client_hold_preserved_0_0_1": hold_preserved,
            "upgraded_after_unhold": upgraded,
        }


def execute(binding: dict, capability: str, case: str, evidence_root: Path) -> dict:
    if (capability, case) not in CASES:
        raise ValueError(f"package distribution driver received unexpected case: {capability}/{case}")
    family = binding["artifact"]["installation"]
    try:
        require_owned_guest(binding)
        # Application-level upgrade/rollback cases require real previous + candidate
        # painted-wolf-code packages and live InstalledApp execution; fail closed honestly.
        if (capability, case) == ("updates", "running-app-upgrade"):
            raise CaseUnavailable(
                "actual previous-version and candidate painted-wolf-code packages and live "
                "InstalledApp session upgrade/restart driver are required",
            )
        if (capability, case) == ("updates", "interrupted-upgrade"):
            raise CaseUnavailable(
                "actual previous-version and candidate painted-wolf-code packages are required "
                "to verify interrupted application upgrade and recovery",
            )
        if (capability, case) == ("updates", "newer-data-rollback-refusal"):
            raise CaseUnavailable(
                "actual previous-version and candidate painted-wolf-code packages and live "
                "InstalledApp newer-data refusal verification are required",
            )
        if (capability, case) == ("distribution", "installation-owner-source-build-fallback"):
            observations = _case_installation_owner_source_build_fallback(binding, family)
        else:
            _require_tools(family)
            os.environ.pop("LINUX_PACKAGE_SIGNING_KEY", None)
            with tempfile.TemporaryDirectory(prefix="paintedwolf-installed-pkg-dist-") as directory:
                work = Path(directory)
                if (capability, case) == ("distribution", "signature-and-tamper-refusal"):
                    observations = _case_signature_and_tamper_refusal(family, work)
                elif (capability, case) == ("distribution", "interrupted-publication"):
                    observations = _case_interrupted_publication(family, work)
                elif (capability, case) == ("distribution", "rotation-and-withdrawal"):
                    observations = _case_rotation_and_withdrawal(family, work)
                elif (capability, case) == ("updates", "source-and-channel-identity"):
                    observations = _case_source_and_channel_identity(binding, family, work)
                else:
                    observations = _case_holds_stale_and_unavailable_source(family, work)
        status = "passed"
    except CaseUnavailable as error:
        observations = {"installation": family, "reason": str(error)}
        status = "unverified"
    except (CaseFailed, OSError, ValueError, KeyError, subprocess.SubprocessError) as error:
        observations = {"installation": family, "error": str(error)}
        status = "failed"
    return retain(binding, capability, case, evidence_root, status, observations)
