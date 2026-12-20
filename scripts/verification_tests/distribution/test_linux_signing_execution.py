"""Linux package signatures are admitted only for the catalog-selected key, trust mode and digest."""

import base64
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

from scripts.ci_policy.host_setup import require_repository_tools
from scripts.linux_release import openpgp, signing, signing_rehearsal

ROOT = Path(__file__).resolve().parents[3]
FINGERPRINT = "A" * 40


def private_key(catalog):
    return catalog.parent / "rehearsal-secret.asc"


def fingerprint(catalog):
    return json.loads(catalog.read_text())["generations"][0]["fingerprint"]


def raw_signature(catalog, subject, digest):
    """Make an unarmored detached signature with the catalog key and the requested digest."""
    selected, public = openpgp.selection(catalog, True)
    output = subject.with_name(f"{subject.name}.{catalog.parent.name}.{digest.lower()}")
    with openpgp.keyring(public, selected["fingerprint"], private_key(catalog).read_bytes()) as home:
        openpgp.run(["gpg", "--batch", "--no-tty", "--yes", "--local-user", selected["fingerprint"],
                     "--digest-algo", digest, "--output", str(output), "--detach-sign", str(subject)], home)
    return output


def rpm_tools(directory, packet, checksig_status=0):
    """PATH shims for the two rpm tools; gpg stays real."""
    log = directory / "calls"
    (directory / "packet").write_text(packet)
    scripts = {
        "rpm": f"""#!/bin/sh
echo "rpm $*" >> '{log}'
case "$*" in *-qp*) printf '%s|(none)|(none)|(none)' "$(cat '{directory}/packet')" ;; esac
""",
        "rpmkeys": f"""#!/bin/sh
echo "rpmkeys $*" >> '{log}'
case "$*" in *--checksig*) exit {checksig_status} ;; esac
""",
    }
    for name, body in scripts.items():
        path = directory / name
        path.write_text(body)
        path.chmod(0o755)
    return log


KEYS = {}


def setUpModule():
    KEYS["directory"] = tempfile.TemporaryDirectory(prefix="pw-linux-signing-test-")
    work = Path(KEYS["directory"].name)
    KEYS.update(work=work, selected=openpgp.ephemeral(work / "selected"), wrong=openpgp.ephemeral(work / "wrong"))


def tearDownModule():
    KEYS.pop("directory").cleanup()


class SigningKeyFixture(unittest.TestCase):
    def setUp(self):
        self.catalog, self.wrong = KEYS["selected"], KEYS["wrong"]
        self.case = Path(tempfile.mkdtemp(dir=KEYS["work"]))
        self.release = self.case / "Release"
        self.release.write_text("Origin: Painted Wolf Code signing test\nSuite: fixture\n")

    def sign(self, kind, destination, catalog=None, private=None):
        catalog = catalog or self.catalog
        return signing.sign(kind, self.release, destination, catalog, private or private_key(catalog), True)


class MetadataSignatureTests(SigningKeyFixture):
    def test_detached_and_clear_signatures_verify_only_for_the_selected_rehearsal_key(self):
        for kind, name in [("detached", "Release.gpg"), ("release", "InRelease")]:
            with self.subTest(kind=kind):
                signature = self.case / name
                receipt = self.sign(kind, signature)
                self.assertEqual((receipt["kind"], receipt["fingerprint"], receipt["digest_algorithm"]),
                                 (kind, fingerprint(self.catalog), "sha512"))
                self.assertEqual(signature.stat().st_mode & 0o777, 0o644)
                signing.verify(kind, self.release, signature, self.catalog, True)
                with self.assertRaises(ValueError):
                    signing.verify(kind, self.release, signature, self.wrong, True)
                with self.assertRaises(ValueError):
                    signing.verify(kind, self.release, signature, signing.CATALOG)
                changed = self.case / ("changed-" + name)
                changed.write_bytes(self.release.read_bytes() + b"Tampered: yes\n")
                with self.assertRaises(ValueError):
                    signing.verify(kind, changed, signature, self.catalog, True)

    def test_sha256_signature_from_the_selected_key_is_refused(self):
        signature = raw_signature(self.catalog, self.release, "SHA256")
        with self.assertRaisesRegex(ValueError, "SHA-512"):
            signing.verify("detached", self.release, signature, self.catalog, True)
        accepted = raw_signature(self.catalog, self.release, "SHA512")
        signing.verify("detached", self.release, accepted, self.catalog, True)

    def test_signature_carrying_an_unselected_second_signer_is_refused(self):
        selected = raw_signature(self.catalog, self.release, "SHA512")
        other = raw_signature(self.wrong, self.release, "SHA512")
        combined = self.case / "Release.sigs"
        combined.write_bytes(selected.read_bytes() + other.read_bytes())
        with self.assertRaises(ValueError):
            signing.verify("detached", self.release, combined, self.catalog, True)

    def test_private_key_of_another_identity_is_refused_without_replacing_the_destination(self):
        destination = self.case / "Release.gpg"
        destination.write_bytes(b"previous signature")
        with self.assertRaisesRegex(ValueError, "private key differs"):
            self.sign("detached", destination, private=private_key(self.wrong))
        self.assertEqual(destination.read_bytes(), b"previous signature")
        self.assertEqual(sorted(path.name for path in self.case.iterdir()), ["Release", "Release.gpg"])

    def test_public_key_must_be_exactly_the_catalog_fingerprint(self):
        extra = self.case / "extra"
        shutil.copytree(self.catalog.parent, extra)
        public = extra / "rehearsal-public.asc"
        public.write_bytes(public.read_bytes() + (self.wrong.parent / "rehearsal-public.asc").read_bytes())
        with self.assertRaisesRegex(ValueError, "extra primary keys"):
            self.sign("detached", self.case / "extra.gpg", catalog=extra / "keys.json")
        swapped = self.case / "swapped"
        shutil.copytree(self.catalog.parent, swapped)
        document = json.loads((swapped / "keys.json").read_text())
        document["generations"][0]["fingerprint"] = fingerprint(self.wrong)
        (swapped / "keys.json").write_text(json.dumps(document))
        with self.assertRaisesRegex(ValueError, "differs from the catalog"):
            self.sign("detached", self.case / "swapped.gpg", catalog=swapped / "keys.json")

    def test_signing_refuses_aliased_or_self_replacing_paths(self):
        alias = self.case / "alias"
        alias.symlink_to(self.release)
        with self.assertRaisesRegex(ValueError, "regular local inputs"):
            signing.sign("detached", alias, self.case / "alias.gpg", self.catalog, private_key(self.catalog), True)
        with self.assertRaisesRegex(ValueError, "cannot replace its subject"):
            self.sign("release", self.release)
        self.assertTrue(self.release.read_text().startswith("Origin:"))


class RpmEnvelopeTests(SigningKeyFixture):
    def packet(self, digest):
        return base64.b64encode(raw_signature(self.catalog, self.release, digest).read_bytes()).decode()

    def test_real_signature_packets_are_admitted_only_with_sha512(self):
        openpgp.require_sha512_packet(self.packet("SHA512"))
        with self.assertRaisesRegex(ValueError, "SHA-512"):
            openpgp.require_sha512_packet(self.packet("SHA256"))

    def test_malformed_packet_framing_is_refused(self):
        packet = bytes([0xC2, 4, 4, 0, 1, 10])
        openpgp.require_sha512_packet(base64.b64encode(packet).decode())
        for changed in [packet[:-1], packet + b"trailing", bytes([0xC2, 224, 4, 0, 1, 10]),
                        bytes([0xC2, 4, 4, 0, 1, 8]), bytes([0xC2, 4, 4, 0, 22, 10]), bytes([0x8B, 4, 4, 0, 1, 10])]:
            with self.subTest(changed=changed), self.assertRaises(ValueError):
                openpgp.require_sha512_packet(base64.b64encode(changed).decode())

    def verify_with(self, packet, checksig_status=0):
        tools = self.case / "tools"
        tools.mkdir()
        log = rpm_tools(tools, packet, checksig_status)
        package = self.case / "fixture.rpm"
        package.write_bytes(b"rpm fixture")
        with patch.dict(os.environ, {"PATH": f"{tools}{os.pathsep}{os.environ['PATH']}"}):
            try:
                openpgp.verify_rpm(package, self.catalog.parent / "rehearsal-public.asc", fingerprint(self.catalog))
            finally:
                calls = log.read_text() if log.exists() else ""
        return calls

    def test_rpm_without_an_openpgp_signature_is_refused_before_digest_checks(self):
        with self.assertRaisesRegex(ValueError, "no OpenPGP signature"):
            self.verify_with("(none)")
        self.assertNotIn("--checksig", (self.case / "tools/calls").read_text())

    def test_rpm_signed_with_sha256_is_refused(self):
        with self.assertRaisesRegex(ValueError, "SHA-512"):
            self.verify_with(self.packet("SHA256"))

    def test_rpm_signature_must_also_pass_the_rpm_keyring_check(self):
        with self.assertRaisesRegex(ValueError, "rpmkeys failed"):
            self.verify_with(self.packet("SHA512"), checksig_status=1)

    def test_selected_sha512_rpm_signature_is_admitted_after_keyring_check(self):
        calls = self.verify_with(self.packet("SHA512"))
        self.assertIn("--initdb", calls)
        self.assertIn("--checksig", calls)

    def test_rpm_verification_refuses_aliases(self):
        alias = self.case / "alias.rpm"
        alias.symlink_to(self.release)
        with self.assertRaisesRegex(ValueError, "regular local package"):
            openpgp.verify_rpm(alias, self.catalog.parent / "rehearsal-public.asc", fingerprint(self.catalog))

    def test_rpm6_openpgp_tag_signature_enforces_sha512_and_refuses_unsigned(self):
        for label, openpgp_packet, expected_error in [
            ("sha512", self.packet("SHA512"), None),
            ("sha256", self.packet("SHA256"), "SHA-512"),
            ("unsigned", "", "no OpenPGP signature"),
        ]:
            with self.subTest(label=label):
                tools = self.case / f"tools-rpm6-{label}"
                tools.mkdir()
                (tools / "openpgp").write_text(openpgp_packet)
                log = tools / "calls"
                rpm_shim = tools / "rpm"
                rpm_shim.write_text(f"""#!/bin/sh
echo "rpm $*" >> '{log}'
case "$*" in
  *--querytags*) printf 'RSAHEADER\\nOPENPGP\\n' ;;
  *OPENPGP*) cat '{tools}/openpgp' ;;
  *-qp*) printf '(none)|(none)|(none)|(none)' ;;
esac
""")
                rpm_shim.chmod(0o755)
                rpmkeys_shim = tools / "rpmkeys"
                rpmkeys_shim.write_text(f"#!/bin/sh\necho \"rpmkeys $*\" >> '{log}'\n")
                rpmkeys_shim.chmod(0o755)
                package = self.case / f"fixture-rpm6-{label}.rpm"
                package.write_bytes(b"rpm6 fixture")
                with patch.dict(os.environ, {"PATH": f"{tools}{os.pathsep}{os.environ['PATH']}"}):
                    if expected_error is None:
                        openpgp.verify_rpm(package, self.catalog.parent / "rehearsal-public.asc", fingerprint(self.catalog))
                        self.assertIn("--checksig", log.read_text())
                    else:
                        with self.assertRaisesRegex(ValueError, expected_error):
                            openpgp.verify_rpm(package, self.catalog.parent / "rehearsal-public.asc", fingerprint(self.catalog))
                        self.assertNotIn("--checksig", log.read_text())

    def test_real_rpm6_openpgp_package_verifies_sha512_and_refuses_invalid_cases(self):
        if sys.platform == "linux":
            require_repository_tools("RPM signing tests", "rpm", "rpmbuild", "rpmsign", "rpmkeys")
        elif not all(shutil.which(tool) for tool in ("rpm", "rpmbuild", "rpmsign", "rpmkeys")):
            self.skipTest("native RPM signing tools are required")
        querytags = subprocess.check_output(["rpm", "--querytags"], text=True).splitlines()
        if "OPENPGP" not in querytags:
            self.skipTest("RPM 6 OPENPGP tag support is required")
        top = self.case / "rpm6-build"
        for name in ["BUILD", "RPMS", "SOURCES", "SPECS", "SRPMS", "BUILDROOT"]:
            (top / name).mkdir(parents=True)
        spec = top / "SPECS/probe.spec"
        spec.write_text(
            "Name: pw-rpm6-probe\nVersion: 1.0.0\nRelease: 1\nSummary: Probe\n"
            "License: Apache-2.0\nBuildArch: noarch\n%description\nProbe\n"
            "%install\nmkdir -p %{buildroot}/etc\necho probe > %{buildroot}/etc/pw-rpm6-probe\n"
            "%files\n/etc/pw-rpm6-probe\n")
        subprocess.run(["rpmbuild", "--define", f"_topdir {top}", "--define", "_rpmformat 6", "-bb", str(spec)],
                       check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        unsigned = self.case / "unsigned-v6.rpm"
        shutil.copyfile(next((top / "RPMS").rglob("*.rpm")), unsigned)
        signed = self.case / "signed-v6.rpm"
        signing.sign("rpm", unsigned, signed, self.catalog, private_key(self.catalog), True)
        legacy = subprocess.check_output(
            ["rpm", "-qp", "--nomanifest", "--qf",
             "%{RSAHEADER:base64}|%{DSAHEADER:base64}|%{SIGGPG:base64}|%{SIGPGP:base64}", str(signed)],
            text=True).split("|")
        self.assertEqual(legacy, ["(none)"] * 4)
        signing.verify("rpm", signed, None, self.catalog, True)
        with self.assertRaisesRegex(ValueError, "no OpenPGP signature"):
            signing.verify("rpm", unsigned, None, self.catalog, True)
        with self.assertRaisesRegex(ValueError, "rpmkeys failed"):
            signing.verify("rpm", signed, None, self.wrong, True)
        tampered = self.case / "tampered-v6.rpm"
        mutated = bytearray(signed.read_bytes())
        mutated[-1] ^= 0xFF
        tampered.write_bytes(mutated)
        with self.assertRaisesRegex(ValueError, "rpmkeys failed"):
            signing.verify("rpm", tampered, None, self.catalog, True)
        sha256_pkg = self.case / "sha256-v6.rpm"
        shutil.copyfile(unsigned, sha256_pkg)
        selected, public = openpgp.selection(self.catalog, True)
        with openpgp.keyring(public, selected["fingerprint"], private_key(self.catalog).read_bytes()) as home:
            options = {"_gpg_name": selected["fingerprint"], "_gpg_path": str(home),
                       "_gpg_digest_algo": "sha256", "__gpg": shutil.which("gpg"),
                       "_openpgp_sign": "gpg", "_openpgp_sign_id": selected["fingerprint"]}
            arguments = ["rpmsign"]
            for key, value in options.items():
                arguments.extend(["--define", f"{key} {value}"])
            openpgp.run([*arguments, "--resign", str(sha256_pkg.resolve())], home)
        with self.assertRaisesRegex(ValueError, "SHA-512"):
            signing.verify("rpm", sha256_pkg, None, self.catalog, True)


class CatalogAndCredentialTests(unittest.TestCase):
    def test_fixture_catalog_cannot_enter_production_or_select_an_ambiguous_generation(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "keys.json"
            row = {"generation": 1, "fingerprint": FINGERPRINT, "public_key": "key.asc"}
            value = {"format_version": 1, "rehearsal": True, "signing_generation": 1, "generations": [row]}
            path.write_text(json.dumps(value))
            with self.assertRaises(ValueError):
                openpgp.selection(path)
            self.assertEqual(openpgp.selection(path, True), (row, path.parent / "key.asc"))
            for mutation in [dict(value, generations=[row, row]), dict(value, signing_generation=True),
                             dict(value, format_version=2),
                             dict(value, generations=[dict(row, public_key="../key.asc")]),
                             dict(value, generations=[dict(row, fingerprint="short-key-id")])]:
                path.write_text(json.dumps(mutation))
                with self.subTest(mutation=mutation), self.assertRaises(ValueError):
                    openpgp.selection(path, True)
        with self.assertRaisesRegex(ValueError, "trust mode"):
            openpgp.selection(signing.CATALOG, True)

    def test_primary_fingerprints_ignore_subkeys_but_retain_extra_primary_keys(self):
        data = f"pub:::::::::\nfpr:::::::::{FINGERPRINT}:\nsub:::::::::\nfpr:::::::::{'B' * 40}:\npub:::::::::\nfpr:::::::::{'C' * 40}:\n"
        self.assertEqual(openpgp.primary_fingerprints(data.encode()), [FINGERPRINT, "C" * 40])
        with self.assertRaises(ValueError):
            openpgp.primary_fingerprints(b"pub:::::::::\nfpr:::::::::abc:\n")

    def test_private_material_requires_one_owned_private_bounded_source(self):
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {}, clear=True):
            path = Path(directory) / "private.asc"
            path.write_bytes(b"fixture")
            path.chmod(0o644)
            with self.assertRaisesRegex(ValueError, "private to its owner"):
                signing.private_material(path)
            path.chmod(0o600)
            self.assertEqual(signing.private_material(path), b"fixture")
            alias = path.parent / "alias.asc"
            alias.symlink_to(path)
            with self.assertRaises(OSError):
                signing.private_material(alias)
            large = path.parent / "large.asc"
            large.write_bytes(b"x" * ((1 << 20) + 1))
            large.chmod(0o600)
            with self.assertRaisesRegex(ValueError, "bounded"):
                signing.private_material(large)
            with self.assertRaisesRegex(ValueError, "is required"):
                signing.private_material(None)
            os.environ["LINUX_PACKAGE_SIGNING_KEY"] = "fixture environment"
            with self.assertRaisesRegex(ValueError, "either"):
                signing.private_material(path)
            self.assertNotIn("LINUX_PACKAGE_SIGNING_KEY", os.environ)
            os.environ["LINUX_PACKAGE_SIGNING_KEY"] = "fixture environment"
            self.assertEqual(signing.private_material(None), b"fixture environment")
            self.assertNotIn("LINUX_PACKAGE_SIGNING_KEY", os.environ)

    def test_tool_processes_never_inherit_publication_credentials(self):
        with tempfile.TemporaryDirectory() as directory, \
                patch.dict(os.environ, {"LINUX_PACKAGE_SIGNING_KEY": "fixture secret", "GH_TOKEN": "fixture token"}):
            output = openpgp.run(["env"], Path(directory)).decode()
        self.assertNotIn("fixture secret", output)
        self.assertNotIn("fixture token", output)
        self.assertIn(f"GNUPGHOME={directory}", output.splitlines())

    def test_failed_tools_are_reported_by_name_and_status_only(self):
        with tempfile.TemporaryDirectory() as directory, self.assertRaisesRegex(ValueError, r"^false failed with exit status 1$"):
            openpgp.run(["false"], Path(directory))


class CommandAdmissionTests(unittest.TestCase):
    def command(self, module, *arguments, env=None):
        return subprocess.run([sys.executable, "-m", module, *arguments], cwd=ROOT, capture_output=True,
                              text=True, env=env or os.environ.copy())

    def test_signing_command_refuses_ephemeral_keys_outside_rehearsal_and_missing_subjects(self):
        with tempfile.TemporaryDirectory() as directory:
            ephemeral = self.command("scripts.linux_release.signing", "ephemeral-key", "--output", directory + "/key")
            self.assertEqual(ephemeral.returncode, 1)
            self.assertIn("confined to explicit rehearsals", ephemeral.stderr)
            self.assertFalse(Path(directory, "key").exists())
            unsigned = self.command("scripts.linux_release.signing", "sign", "--output", directory + "/out")
            self.assertEqual(unsigned.returncode, 1)
            self.assertIn("subject is required", unsigned.stderr)

    def test_rehearsal_command_requires_its_native_tools_before_writing_a_receipt(self):
        with tempfile.TemporaryDirectory() as directory:
            tools = Path(directory) / "tools"
            tools.mkdir()
            (tools / "python3").symlink_to(sys.executable)
            receipt = Path(directory) / "receipt.json"
            result = self.command("scripts.linux_release.signing_rehearsal", "--receipt", str(receipt),
                                  env={**os.environ, "PATH": str(tools)})
        self.assertEqual(result.returncode, 2)
        self.assertIn("gpg is required", result.stderr)
        self.assertFalse(receipt.exists())

    def test_rehearsal_admission_fails_when_an_invalid_case_is_admitted(self):
        signing_rehearsal.rejected(lambda: openpgp.selection(signing.CATALOG, True))
        with self.assertRaisesRegex(ValueError, "invalid signing case was admitted"):
            signing_rehearsal.rejected(lambda: None)

    def test_rehearsal_drops_production_material_and_requires_candidate_rpms(self):
        with tempfile.TemporaryDirectory() as directory, \
                patch.dict(os.environ, {"LINUX_PACKAGE_SIGNING_KEY": "production secret"}):
            work, candidates = Path(directory) / "work", Path(directory) / "candidates"
            work.mkdir()
            candidates.mkdir()
            with self.assertRaisesRegex(ValueError, "requires candidate RPMs"):
                signing_rehearsal.rehearse(work, candidates, ("x86_64",))
            self.assertNotIn("LINUX_PACKAGE_SIGNING_KEY", os.environ)
            for name in ["InRelease", "Release.gpg"]:
                signing.verify("release" if name == "InRelease" else "detached", work / "Release",
                               work / name, work / "key/keys.json", True)


if __name__ == "__main__":
    unittest.main()
