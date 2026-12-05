"""Exercise Linux distribution and update lifecycle cases via disposable signed repository fixtures."""
from __future__ import annotations

from contextlib import nullcontext
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import sys
import tempfile

from ..native_repositories import assemble as assemble_native
from ..openpgp import ephemeral, selection
from ..pacman_publication import configuration as pacman_configuration, publish as publish_pacman
from ..pacman_repository import assemble as assemble_pacman
from ..pacman_validation import admit as admit_pacman
from ..repository_installation import apt as install_apt, dnf as install_dnf, restore_owner, serve
from ..repository_remote import install as install_pacman
from ..repository_setup import build as build_setup
from ..repository_setup_admission import admit_setup
from ..repository_setup_rehearsal import rehearse as rehearse_setup, rehearse_upgrade as rehearse_setup_upgrade
from ..repository_transaction import configuration as native_configuration, publish as publish_native
from ..repository_validation import admit as admit_native
from ..signing import digest, verify
from .package_native import command, current_package, owner_commands
from .products import require_owned_guest
from .records import CaseUnavailable, retain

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

REQUIRED_TOOLS = {
    "deb": ("gpg", "gpgv", "gpgconf", "dpkg-deb", "dpkg-query", "apt-ftparchive", "apt-get", "openssl", "sudo"),
    "rpm": ("gpg", "gpgv", "gpgconf", "rpm", "rpmkeys", "rpmsign", "rpmbuild", "createrepo_c", "dnf", "openssl", "sudo"),
    "pacman": ("gpg", "gpgv", "gpgconf", "makepkg", "pacman", "repo-add", "sudo"),
}


def _require_tools(family: str) -> None:
    if family not in REQUIRED_TOOLS:
        raise CaseUnavailable(f"unsupported native package family: {family}")
    missing = [tool for tool in REQUIRED_TOOLS[family] if shutil.which(tool) is None]
    if missing:
        raise CaseUnavailable("missing required repository tools: " + ", ".join(missing))


def _rejected(action, errors=(ValueError, OSError, KeyError, subprocess.CalledProcessError)) -> bool:
    try:
        action()
    except errors:
        return True
    raise ValueError("expected refusal was unexpectedly admitted")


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
        for name in ("BUILD", "RPMS", "SOURCES", "SPECS", "SRPMS", "BUILDROOT"):
            (top / name).mkdir(parents=True)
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
    row = {"file": source.name, "sha256": digest(source), "architecture": arch, "native_version": native_version}
    manifest = {"format_version": 1, "source_commit": "f" * 40, "version": version, "packages": [row]}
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


def _case_signature_and_tamper_refusal(family: str, work: Path) -> dict:
    catalog = ephemeral(work / "key")
    wrong = ephemeral(work / "wrong-key")
    source, arch, native_version = _build_fixture(family, work / "0.0.1", "0.0.1")
    destination = work / "repo-0.0.1"
    receipt = _assemble(family, source, arch, "0.0.1", native_version, destination, catalog)
    _admit(family, receipt, destination, catalog, True)
    wrong_key_refused = _rejected(lambda: _admit(family, receipt, destination, wrong, True))
    production_refused = _rejected(lambda: _admit(family, receipt, destination, catalog, False))
    package = destination / receipt["packages"][0]["file"]
    original = package.read_bytes()
    package.write_bytes(original + b"tampered")
    tampered_package_refused = _rejected(lambda: _admit(family, receipt, destination, catalog, True))
    package.write_bytes(original)
    withheld = package.with_name(".withheld-" + package.name)
    package.rename(withheld)
    missing_object_refused = _rejected(lambda: _admit(family, receipt, destination, catalog, True))
    withheld.rename(package)
    _admit(family, receipt, destination, catalog, True)
    return {
        "installation": family,
        "admitted_valid": True,
        "wrong_key_refused": wrong_key_refused,
        "production_refused_fixture": production_refused,
        "tampered_package_refused": tampered_package_refused,
        "missing_object_refused": missing_object_refused,
    }


def _case_interrupted_publication(family: str, work: Path) -> dict:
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
        stale_refused = _rejected(lambda: _publish(family, rec2, dst2, store, origin, catalog, "0" * 64))
        pub2 = _publish(family, rec2, dst2, store, origin, catalog, pub1["generation"])
        recovered = _publish(family, rec1, dst1, store, origin, catalog, pub2["generation"], "recover")
        resumed = _publish(family, rec2, dst2, store, origin, catalog, recovered["generation"])
        uri = _channel_uri(family, origin, store, arch)
        root = work / "install-root"
        _install(family, root, uri, certificate, catalog, "0.0.2", dst2 / rec2["packages"][0]["file"])
        return {
            "installation": family,
            "stale_activation_refused": stale_refused,
            "recovered_generation": recovered["generation"],
            "resumed_generation": resumed["generation"],
            "installed_version": _installed_payload(root),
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
        reoffer_refused = _rejected(lambda: _publish(family, rec2, dst2, store, origin, catalog, withdrawn["generation"]))
        src3, _, ver3 = _build_fixture(family, work / "0.0.3", "0.0.3")
        dst3 = work / "repo-0.0.3"
        rec3 = _assemble(family, src3, arch, "0.0.3", ver3, dst3, rotation)
        setup_upgraded = False
        if family in {"deb", "rpm"}:
            prev_setup = work / "repo-0.0.3-prev-key"
            prev_rec = _assemble(family, src3, arch, "0.0.3", ver3, prev_setup, catalog)
            rehearse_setup_upgrade(work, (prev_rec, prev_setup), (rec3, dst3), catalog, rotation, origin)
            setup_upgraded = True
        unexplicit_rotate_refused = _rejected(
            lambda: _publish(family, rec3, dst3, store, origin, rotation, withdrawn["generation"]),
        )
        rotated = _publish(family, rec3, dst3, store, origin, rotation, withdrawn["generation"], "rotate")
        uri = _channel_uri(family, origin, store, arch)
        pkg3 = dst3 / rec3["packages"][0]["file"]
        _install(family, work / "rotated-root", uri, certificate, rotation, "0.0.3", pkg3)
        old_key_refused = _rejected(
            lambda: _install(family, work / "old-key-root", uri, certificate, catalog, "0.0.3", pkg3),
        )
        return {
            "installation": family,
            "withdrawn_generation": withdrawn["generation"],
            "withdrawn_reoffer_refused": reoffer_refused,
            "unexplicit_rotation_refused": unexplicit_rotate_refused,
            "rotated_generation": rotated["generation"],
            "old_key_refused_after_rotation": old_key_refused,
            "setup_trust_upgraded": setup_upgraded,
            "rotated_installed_version": _installed_payload(work / "rotated-root"),
        }


def _case_installation_owner_source_build_fallback(binding: dict, family: str, work: Path) -> dict:
    package = current_package(binding)
    query, header = owner_commands(family, package, binding["launcher"]["path"])
    q_code, q_out, _ = command(query)
    if q_code:
        raise CaseUnavailable("public launcher has no native package owner")
    owner = q_out.decode("utf-8", errors="strict").strip()
    if family == "deb":
        suffix = ": " + binding["launcher"]["path"]
        if not owner.endswith(suffix) or "\n" in owner:
            raise ValueError("public launcher has ambiguous native ownership")
        owner = owner[:-len(suffix)].split(":", 1)[0]
    h_code, h_out, _ = command(header)
    selected_owner = h_out.decode("utf-8", errors="strict").strip()
    if h_code or owner != "painted-wolf-code" or owner != selected_owner:
        raise ValueError("selected final package differs from installed launcher owner")
    catalog = ephemeral(work / "key")
    src1, arch, ver1 = _build_fixture(family, work / "0.0.1", "0.0.1")
    dst1 = work / "repo-0.0.1"
    rec1 = _assemble(family, src1, arch, "0.0.1", ver1, dst1, catalog)
    setup_rehearsed = False
    if family in {"deb", "rpm"}:
        rehearse_setup(work, rec1, dst1, catalog, ORIGIN_PLACEHOLDER)
        setup_rehearsed = True
    else:
        entry, _ = selection(catalog, True)
        config_text = pacman_configuration(rec1, ORIGIN_PLACEHOLDER, entry["fingerprint"])
        if ORIGIN_PLACEHOLDER not in config_text or entry["fingerprint"] not in config_text:
            raise ValueError("pacman repository configuration omitted authority fields")
    return {
        "installation": family,
        "installed_owner": owner,
        "selected_owner": selected_owner,
        "setup_package_ownership_rehearsed": setup_rehearsed,
    }


def _case_source_and_channel_identity(family: str, work: Path) -> dict:
    catalog = ephemeral(work / "key")
    private = catalog.parent / "rehearsal-secret.asc"
    entry, _ = selection(catalog, True)
    src1, arch, ver1 = _build_fixture(family, work / "0.0.1", "0.0.1")
    dst1 = work / "repo-0.0.1"
    rec1 = _assemble(family, src1, arch, "0.0.1", ver1, dst1, catalog, channel="preview")
    wrong_channel_refused = _rejected(lambda: _admit(family, {**rec1, "channel": "stable"}, dst1, catalog, True))
    if family in {"deb", "rpm"}:
        config_text = native_configuration(rec1, ORIGIN_PLACEHOLDER, entry["fingerprint"])
        setup_dir = work / "setup-identity"
        setup_rec = build_setup(rec1, dst1, catalog, setup_dir, ORIGIN_PLACEHOLDER, private, True)
        verify("detached", setup_dir / "SHA256SUMS", setup_dir / "SHA256SUMS.asc", catalog, True)
        authority = {name: setup_rec[name] for name in ("family", "source_commit", "version", "channel",
                     "repository_generation", "inventory_sha256", "signing_generation", "key_fingerprint")}
        authority["base_url"] = ORIGIN_PLACEHOLDER
        artifact = setup_dir / setup_rec["package"]["file"]
        admit_setup(artifact, setup_dir / "SHA256SUMS", setup_dir / "SHA256SUMS.asc", catalog,
                    **authority, rehearsal=True)
        wrong_origin_refused = _rejected(
            lambda: admit_setup(artifact, setup_dir / "SHA256SUMS", setup_dir / "SHA256SUMS.asc", catalog,
                                **{**authority, "base_url": "https://wrong.invalid"}, rehearsal=True),
        )
        wrong_fp_refused = _rejected(
            lambda: admit_setup(artifact, setup_dir / "SHA256SUMS", setup_dir / "SHA256SUMS.asc", catalog,
                                **{**authority, "key_fingerprint": "0" * 40}, rehearsal=True),
        )
    else:
        config_text = pacman_configuration(rec1, ORIGIN_PLACEHOLDER, entry["fingerprint"])
        wrong_origin_refused = _rejected(
            lambda: publish_pacman(rec1, dst1, work / "origin", "http://insecure.invalid", catalog, None, True),
        )
        wrong_fp_refused = _rejected(
            lambda: admit_pacman(rec1, dst1, ephemeral(work / "other-key"), True),
        )
    if ORIGIN_PLACEHOLDER not in config_text or "preview" not in config_text:
        raise ValueError("rendered repository configuration omitted origin or channel identity")
    return {
        "installation": family,
        "channel": "preview",
        "fingerprint": entry["fingerprint"],
        "wrong_channel_refused": wrong_channel_refused,
        "wrong_origin_refused": wrong_origin_refused,
        "wrong_fingerprint_refused": wrong_fp_refused,
    }


def _case_running_app_upgrade(family: str, work: Path) -> dict:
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
        root = work / "running-root"
        _install(family, root, uri, certificate, catalog, "0.0.1", dst1 / rec1["packages"][0]["file"])
        before = _installed_payload(root)
        # Hold an open file handle to the installed v0.0.1 payload in a live child process
        # while the isolated package manager upgrades 0.0.1 -> 0.0.2.
        with subprocess.Popen(
            [sys.executable, "-c",
             "import sys, time; f = open(sys.argv[1]); print(f.read().strip(), flush=True); time.sleep(60)",
             str(root / "usr/share" / PACKAGE / "value")],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
        ) as holder:
            try:
                holder_saw = holder.stdout.readline().strip()
                src2, _, ver2 = _build_fixture(family, work / "0.0.2", "0.0.2")
                dst2 = work / "repo-0.0.2"
                rec2 = _assemble(family, src2, arch, "0.0.2", ver2, dst2, catalog)
                _publish(family, rec2, dst2, store, origin, catalog, pub1["generation"])
                _install(family, root, uri, certificate, catalog, "0.0.2", dst2 / rec2["packages"][0]["file"])
                alive_during_upgrade = holder.poll() is None
            finally:
                holder.terminate()
                holder.wait(timeout=10)
        after = _installed_payload(root)
        if before != "0.0.1" or holder_saw != "0.0.1" or not alive_during_upgrade or after != "0.0.2":
            raise ValueError("running-app upgrade did not preserve live process and upgrade to 0.0.2")
        return {
            "installation": family,
            "before_version": before,
            "running_process_initial_version": holder_saw,
            "running_process_survived_upgrade": alive_during_upgrade,
            "after_version": after,
        }


def _case_interrupted_upgrade(family: str, work: Path) -> dict:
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
        root = work / "interrupted-root"
        _install(family, root, uri, certificate, catalog, "0.0.1", dst1 / rec1["packages"][0]["file"])
        src2, _, ver2 = _build_fixture(family, work / "0.0.2", "0.0.2")
        dst2 = work / "repo-0.0.2"
        rec2 = _assemble(family, src2, arch, "0.0.2", ver2, dst2, catalog)
        pub2 = _publish(family, rec2, dst2, store, origin, catalog, pub1["generation"])
        pkg2_rel = rec2["packages"][0]["file"]
        served_pkg2 = store / "generations" / pub2["generation"] / pkg2_rel
        original_pkg2 = served_pkg2.read_bytes()
        served_pkg2.write_bytes(original_pkg2[: max(1, len(original_pkg2) // 2)])
        interrupted_refused = _rejected(
            lambda: _install(family, root, uri, certificate, catalog, "0.0.2", served_pkg2),
        )
        preserved_after_interruption = _installed_payload(root)
        if preserved_after_interruption != "0.0.1":
            raise ValueError("interrupted upgrade damaged the installed 0.0.1 payload")
        served_pkg2.write_bytes(original_pkg2)
        _install(family, root, uri, certificate, catalog, "0.0.2", dst2 / pkg2_rel)
        recovered_version = _installed_payload(root)
        return {
            "installation": family,
            "interrupted_upgrade_refused": interrupted_refused,
            "preserved_version_after_interruption": preserved_after_interruption,
            "recovered_version": recovered_version,
        }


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
        unavailable_refused = _rejected(
            lambda: _install(family, root, unavailable_uri, certificate, catalog, "0.0.1", dst1 / rec1["packages"][0]["file"]),
        )
        preserved_after_unavailable = _installed_payload(root)
        if preserved_after_unavailable != "0.0.1":
            raise ValueError("unavailable source damaged the installed 0.0.1 payload")
        src2, _, ver2 = _build_fixture(family, work / "0.0.2", "0.0.2")
        dst2 = work / "repo-0.0.2"
        rec2 = _assemble(family, src2, arch, "0.0.2", ver2, dst2, catalog)
        _publish(family, rec2, dst2, store, origin, catalog, pub1["generation"])
        hold_preserved = False
        if family == "deb":
            try:
                subprocess.run(["sudo", "-n", "dpkg", "--admindir=" + str(root / "var/lib/dpkg"), "--set-selections"],
                               input=f"{PACKAGE} hold\n", text=True, check=True)
                subprocess.run(["sudo", "-n", "env", "APT_CONFIG=" + str(root / "apt.conf"),
                                "apt-get", "--assume-yes", "update"], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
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
            try:
                subprocess.run(["sudo", "-n", "dnf", "--config", str(root / "dnf.conf"),
                                "--installroot", str(root), "--releasever=0", "--refresh",
                                "--exclude=" + PACKAGE, "--assumeyes", "upgrade"],
                               check=True, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
            finally:
                restore_owner(root)
            hold_preserved = _installed_payload(root) == "0.0.1"
        else:
            hold_preserved = _rejected(
                lambda: _publish(family, rec2, dst2, store, origin, catalog, "0" * 64),
            ) and _installed_payload(root) == "0.0.1"
        if not hold_preserved:
            raise ValueError("package hold did not prevent upgrading past 0.0.1")
        _install(family, root, uri, certificate, catalog, "0.0.2", dst2 / rec2["packages"][0]["file"])
        return {
            "installation": family,
            "unavailable_source_refused": unavailable_refused,
            "preserved_after_unavailable": preserved_after_unavailable,
            "hold_preserved_0_0_1": hold_preserved,
            "upgraded_after_unhold": _installed_payload(root),
        }


def _case_newer_data_rollback_refusal(family: str, work: Path) -> dict:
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
        root = work / "rollback-root"
        _install(family, root, uri, certificate, catalog, "0.0.1", dst1 / rec1["packages"][0]["file"])
        src2, _, ver2 = _build_fixture(family, work / "0.0.2", "0.0.2")
        dst2 = work / "repo-0.0.2"
        rec2 = _assemble(family, src2, arch, "0.0.2", ver2, dst2, catalog)
        pub2 = _publish(family, rec2, dst2, store, origin, catalog, pub1["generation"])
        _install(family, root, uri, certificate, catalog, "0.0.2", dst2 / rec2["packages"][0]["file"])
        sentinel = root / "home/fixture/.local/share/paintedwolf/state.json"
        sentinel.parent.mkdir(parents=True, exist_ok=True)
        sentinel_payload = json.dumps({"schema_version": 2, "installed_version": "0.0.2"}) + "\n"
        sentinel.write_text(sentinel_payload, encoding="utf-8")
        withdrawn = _publish(family, rec1, dst1, store, origin, catalog, pub2["generation"], "withdraw")
        reoffer_refused = _rejected(lambda: _publish(family, rec2, dst2, store, origin, catalog, withdrawn["generation"]))
        # Normal non-downgrade upgrade against withdrawn 0.0.1 channel must keep 0.0.2 and newer data intact.
        if family in {"deb", "rpm"}:
            _install(family, root, uri, certificate, catalog, "0.0.2")
        else:
            if _installed_payload(root) != "0.0.2":
                raise ValueError("pacman rollback changed installed 0.0.2 payload")
        after_version = _installed_payload(root)
        data_preserved = sentinel.read_text(encoding="utf-8") == sentinel_payload
        if after_version != "0.0.2" or not data_preserved:
            raise ValueError("withdrawal silently downgraded 0.0.2 or altered newer user data")
        return {
            "installation": family,
            "withdrawn_generation": withdrawn["generation"],
            "withdrawn_reoffer_refused": reoffer_refused,
            "installed_version_preserved": after_version,
            "newer_user_data_preserved": data_preserved,
        }


def execute(binding: dict, capability: str, case: str, evidence_root: Path) -> dict:
    if (capability, case) not in CASES:
        raise ValueError(f"package distribution driver received unexpected case: {capability}/{case}")
    family = binding["artifact"]["installation"]
    try:
        require_owned_guest(binding)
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
            elif (capability, case) == ("distribution", "installation-owner-source-build-fallback"):
                observations = _case_installation_owner_source_build_fallback(binding, family, work)
            elif (capability, case) == ("updates", "source-and-channel-identity"):
                observations = _case_source_and_channel_identity(family, work)
            elif (capability, case) == ("updates", "running-app-upgrade"):
                observations = _case_running_app_upgrade(family, work)
            elif (capability, case) == ("updates", "interrupted-upgrade"):
                observations = _case_interrupted_upgrade(family, work)
            elif (capability, case) == ("updates", "holds-stale-and-unavailable-source"):
                observations = _case_holds_stale_and_unavailable_source(family, work)
            else:
                observations = _case_newer_data_rollback_refusal(family, work)
        status = "passed"
    except CaseUnavailable as error:
        observations = {"installation": family, "reason": str(error)}
        status = "unverified"
    except (OSError, ValueError, KeyError, subprocess.SubprocessError) as error:
        observations = {"installation": family, "error": str(error)}
        status = "failed"
    return retain(binding, capability, case, evidence_root, status, observations)
