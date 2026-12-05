"""Unit tests for Linux distribution and updates installed case drivers (Slice D)."""
from __future__ import annotations

from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from scripts.linux_release.installed_cases import package_distribution, packages


class InstalledPackagesDistributionTests(unittest.TestCase):
    def _binding(self, path: Path, family: str = "deb") -> dict:
        path.chmod(0o600)
        return {
            "source_commit": "a" * 40,
            "artifact": {
                "id": path.name,
                "installation": family,
                "architecture": "amd64",
                "source_commit": "a" * 40,
                "identity": {"kind": "file", "sha256": hashlib.sha256(path.read_bytes()).hexdigest()},
            },
            "launcher": {"path": "/usr/bin/painted-wolf-code"},
            "install_root": "/opt/painted-wolf-code",
            "case_inputs": {"native_packages": {"format_version": 1, "current_package": str(path)}},
        }

    def test_all_nine_slice_d_cases_are_registered(self):
        expected = {
            ("distribution", "signature-and-tamper-refusal"),
            ("distribution", "interrupted-publication"),
            ("distribution", "rotation-and-withdrawal"),
            ("distribution", "installation-owner-source-build-fallback"),
            ("updates", "source-and-channel-identity"),
            ("updates", "running-app-upgrade"),
            ("updates", "interrupted-upgrade"),
            ("updates", "holds-stale-and-unavailable-source"),
            ("updates", "newer-data-rollback-refusal"),
        }
        self.assertEqual(package_distribution.CASES, expected)

    def test_missing_tools_retains_unverified_without_claiming_pass(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution.shutil, "which", return_value=None):
                result = packages.execute(
                    self._binding(pkg), "distribution", "signature-and-tamper-refusal", root / "evidence",
                )
            self.assertEqual(result["status"], "unverified")
            doc = json.loads((root / "evidence/distribution/signature-and-tamper-refusal/execution.json").read_text())
            self.assertIn("missing required repository tools", doc["observations"]["reason"])

    def test_signature_and_tamper_refusal_verifies_all_negative_paths(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")

            def fake_ephemeral(directory: Path) -> Path:
                directory.mkdir(parents=True, exist_ok=True)
                catalog = directory / "trust.json"
                catalog.write_text(json.dumps({"signing_generation": 1, "generations": [{"generation": 1}]}))
                (directory / "rehearsal-secret.asc").write_text("secret")
                return catalog

            def fake_build(family, work, version):
                work.mkdir(parents=True, exist_ok=True)
                p = work / f"paintedwolf-repository-fixture_{version}-1_amd64.deb"
                p.write_bytes(f"deb-{version}".encode())
                return p, "amd64", version + "-1"

            def fake_assemble(family, source, arch, version, native_version, destination, catalog, channel="preview"):
                destination.mkdir(parents=True, exist_ok=True)
                target = destination / source.name
                target.write_bytes(source.read_bytes())
                return {
                    "family": family, "channel": channel, "version": version,
                    "packages": [{"file": source.name, "sha256": hashlib.sha256(source.read_bytes()).hexdigest()}],
                    "catalog": str(catalog),
                }

            def fake_admit(family, receipt, destination, catalog, rehearsal=True):
                if not rehearsal:
                    raise ValueError("production refuses rehearsal fixture")
                if str(catalog) != receipt["catalog"]:
                    raise ValueError("wrong key")
                target = destination / receipt["packages"][0]["file"]
                if not target.is_file():
                    raise ValueError("missing object")
                if hashlib.sha256(target.read_bytes()).hexdigest() != receipt["packages"][0]["sha256"]:
                    raise ValueError("tampered bytes")

            with patch.dict(os.environ, {"LINUX_PACKAGE_SIGNING_KEY": "should-be-scrubbed"}), \
                    patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "ephemeral", side_effect=fake_ephemeral), \
                    patch.object(package_distribution, "_build_fixture", side_effect=fake_build), \
                    patch.object(package_distribution, "_assemble", side_effect=fake_assemble), \
                    patch.object(package_distribution, "_admit", side_effect=fake_admit):
                result = packages.execute(
                    self._binding(pkg), "distribution", "signature-and-tamper-refusal", root / "evidence",
                )
                self.assertNotIn("LINUX_PACKAGE_SIGNING_KEY", os.environ)
            self.assertEqual(result["status"], "passed")
            doc = json.loads((root / "evidence/distribution/signature-and-tamper-refusal/execution.json").read_text())
            obs = doc["observations"]
            self.assertTrue(obs["admitted_valid"])
            self.assertTrue(obs["wrong_key_refused"])
            self.assertTrue(obs["production_refused_fixture"])
            self.assertTrue(obs["tampered_package_refused"])
            self.assertTrue(obs["missing_object_refused"])

    def test_interrupted_upgrade_and_running_app_upgrade_and_rollback(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")

            @contextmanager
            def fake_serve(work: Path):
                (work / "origin").mkdir(exist_ok=True)
                yield "https://127.0.0.1:44443", work / "tls.crt"

            def fake_ephemeral(directory: Path) -> Path:
                directory.mkdir(parents=True, exist_ok=True)
                catalog = directory / "trust.json"
                catalog.write_text(json.dumps({"signing_generation": 1, "generations": [{"generation": 1}]}))
                return catalog

            def fake_build(family, work, version):
                work.mkdir(parents=True, exist_ok=True)
                p = work / f"paintedwolf-repository-fixture_{version}-1_amd64.deb"
                p.write_bytes(f"payload-bytes-{version}".encode())
                return p, "amd64", version + "-1"

            def fake_assemble(family, source, arch, version, native_version, destination, catalog, channel="preview"):
                destination.mkdir(parents=True, exist_ok=True)
                target = destination / source.name
                target.write_bytes(source.read_bytes())
                return {
                    "family": family, "channel": channel, "version": version,
                    "packages": [{"file": source.name, "sha256": hashlib.sha256(source.read_bytes()).hexdigest()}],
                }

            state = {"active": None, "withdrawn": set(), "generations": {}}

            def fake_publish(family, receipt, destination, store, origin, catalog, previous, operation="publish"):
                if previous == "0" * 64:
                    raise ValueError("stale activation")
                gen = f"{receipt['version']}-{operation}"
                if operation == "publish" and receipt["version"] in state["withdrawn"]:
                    raise ValueError("withdrawn generation reoffer refused")
                if operation == "withdraw":
                    state["withdrawn"].add("0.0.2")
                target_dir = store / "generations" / gen
                target_dir.mkdir(parents=True, exist_ok=True)
                fname = receipt["packages"][0]["file"]
                (target_dir / fname).write_bytes((destination / fname).read_bytes())
                state["active"] = gen
                state["generations"][gen] = (receipt, target_dir / fname)
                return {"generation": gen}

            def fake_install(family, install_root, uri, cert, catalog, version, package_path=None):
                if "unavailable" in str(uri):
                    raise subprocess.CalledProcessError(1, ["apt-get"])
                receipt, served = state["generations"][state["active"]]
                if hashlib.sha256(served.read_bytes()).hexdigest() != receipt["packages"][0]["sha256"]:
                    raise subprocess.CalledProcessError(1, ["apt-get"])
                val_path = install_root / "usr/share" / package_distribution.PACKAGE / "value"
                val_path.parent.mkdir(parents=True, exist_ok=True)
                # Non-downgrade: never replace 0.0.2 with 0.0.1
                if val_path.exists() and val_path.read_text().strip() == "0.0.2" and receipt["version"] == "0.0.1":
                    return
                val_path.write_text(receipt["version"] + "\n")

            patches = (
                patch.object(package_distribution, "require_owned_guest"),
                patch.object(package_distribution, "_require_tools"),
                patch.object(package_distribution, "serve", side_effect=fake_serve),
                patch.object(package_distribution, "ephemeral", side_effect=fake_ephemeral),
                patch.object(package_distribution, "_build_fixture", side_effect=fake_build),
                patch.object(package_distribution, "_assemble", side_effect=fake_assemble),
                patch.object(package_distribution, "_publish", side_effect=fake_publish),
                patch.object(package_distribution, "_install", side_effect=fake_install),
            )
            with patches[0], patches[1], patches[2], patches[3], patches[4], patches[5], patches[6], patches[7]:
                for case in ("running-app-upgrade", "interrupted-upgrade", "newer-data-rollback-refusal"):
                    state["active"] = None
                    state["withdrawn"].clear()
                    state["generations"].clear()
                    result = packages.execute(self._binding(pkg), "updates", case, root / "evidence")
                    self.assertEqual(result["status"], "passed", msg=f"case {case} failed")

    def test_installation_owner_case_verifies_owner_and_setup_rehearsal(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            replies = [(0, b"painted-wolf-code: /usr/bin/painted-wolf-code\n", b""),
                       (0, b"painted-wolf-code\n", b"")]
            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "command", side_effect=replies), \
                    patch.object(package_distribution, "ephemeral", return_value=root / "trust.json"), \
                    patch.object(package_distribution, "_build_fixture", return_value=(pkg, "amd64", "0.0.1-1")), \
                    patch.object(package_distribution, "_assemble", return_value={"family": "deb"}), \
                    patch.object(package_distribution, "rehearse_setup") as rehearse:
                result = packages.execute(
                    self._binding(pkg), "distribution", "installation-owner-source-build-fallback", root / "evidence",
                )
            self.assertEqual(result["status"], "passed")
            rehearse.assert_called_once()

    def test_failed_assertion_retains_failed_status(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary).resolve()
            pkg = root / "selected.deb"
            pkg.write_bytes(b"package")
            with patch.object(package_distribution, "require_owned_guest"), \
                    patch.object(package_distribution, "_require_tools"), \
                    patch.object(package_distribution, "_case_source_and_channel_identity",
                                 side_effect=ValueError("channel mismatch")):
                result = packages.execute(
                    self._binding(pkg), "updates", "source-and-channel-identity", root / "evidence",
                )
            self.assertEqual(result["status"], "failed")
            doc = json.loads((root / "evidence/updates/source-and-channel-identity/execution.json").read_text())
            self.assertEqual(doc["observations"]["error"], "channel mismatch")


if __name__ == "__main__":
    unittest.main()
