"""Qualification rows retain each installation, architecture and native obligation."""

import copy
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

from linux_release import support_matrix
from linux_release.support_matrix import CATALOG, expand


class LinuxSupportMatrixTests(unittest.TestCase):
    def setUp(self):
        self.catalog = json.loads(CATALOG.read_text(encoding="utf-8"))

    def test_rows_cover_each_declared_combination_with_stable_identity(self):
        rows = expand(self.catalog)
        expected = {
            "/".join((environment["id"], installation, architecture, capability["id"]))
            for environment in self.catalog["environments"]
            for installation in environment["installations"]
            for architecture in environment["architectures"]
            for capability in self.catalog["capabilities"]
        }
        self.assertEqual({row["id"] for row in rows}, expected)
        self.assertEqual(len(rows), len(expected))
        reordered = copy.deepcopy(self.catalog)
        for field in ("architectures", "installations", "capabilities", "environments"):
            reordered[field].reverse()
        self.assertEqual(expand(reordered), rows)
        for row in rows:
            self.assertTrue(row["issues"])
            self.assertTrue(row["cases"])
            self.assertEqual(row["emulation_allowed"], row["tier"] == "installed-functional")

    def test_native_dispatch_and_declared_release_helpers_require_complete_families(self):
        from linux_release import payload as linux_payload
        families = support_matrix.package_families()
        self.assertEqual(set(families), {"deb", "rpm", "pacman"})
        dispatched = support_matrix.native_dispatch(**{family: family for family in families})
        self.assertEqual(dispatched.keys(), families.keys())
        self.assertEqual(set(support_matrix.setup_packages()), {"deb", "rpm"})
        self.assertEqual(support_matrix.nix_systems(), {"x86_64": "x86_64-linux", "aarch64": "aarch64-linux"})
        self.assertEqual(set(support_matrix.release_systems()), {"darwin", "linux", "windows"})
        for modified in (dict(families, extra={}), {k: v for k, v in families.items() if k != "rpm"}):
            with patch.object(support_matrix, "package_families", return_value=modified):
                with self.assertRaises(ValueError):
                    support_matrix.native_dispatch(deb=1, rpm=2, pacman=3)
        loaded_payload = linux_payload.load()
        self.assertEqual(loaded_payload["application"], "painted-wolf-code")
        self.assertEqual(loaded_payload["document_probe"], {"engine": "pw", "document_core": "pw-document-core"})
        self.assertIn("pw-generations", loaded_payload["native_package_only"])

    def test_native_publication_and_local_operations_require_complete_family_support(self):
        from linux_release.release_repositories import repository_publishers
        from linux_release.installed_cases.native_package.native import operations
        families = support_matrix.package_families()
        publishers = repository_publishers()
        self.assertEqual(publishers.keys(), families.keys())
        for family in families:
            self.assertTrue(callable(publishers[family]))
            remove, install = operations(family, Path("artifact"), "painted-wolf-code")
            self.assertIn("painted-wolf-code", remove)
            self.assertIn("artifact", install)
        for modified in (dict(families, extra={}), {k: v for k, v in families.items() if k != "rpm"}):
            with patch.object(support_matrix, "package_families", return_value=modified):
                with self.assertRaises(ValueError):
                    repository_publishers()
                with self.assertRaises(ValueError):
                    operations("deb", Path("artifact"), "painted-wolf-code")

    def test_native_arch_is_distinct_from_nix_and_does_not_invent_artix_arm(self):
        rows = expand(self.catalog)
        native_arm = [row for row in rows if row["architecture"] == "arm64"
                      and row["installation"] == "pacman"]
        self.assertTrue(any(row["environment"] == "arch-arm-plasma" for row in native_arm))
        self.assertFalse(any(row["environment"].startswith("artix") for row in native_arm))
        nix = {row["installation"] for row in rows if row["environment"].startswith("nixos")}
        self.assertEqual(nix, {"nixos-system", "nix-package", "nix-profile", "home-manager", "nix-run"})
        self.assertFalse(any(row["emulation_allowed"] for row in rows
                             if row["tier"].startswith("native-")))

    def test_artix_retains_openrc_and_both_maintained_protocol_classes(self):
        environments = {row["id"]: row for row in self.catalog["environments"]}
        self.assertNotIn("artix-openrc", environments)
        selected = {"artix-openrc-plasma-wayland": ("Plasma", "Wayland", "KDE"),
                    "artix-openrc-xfce-x11": ("Xfce", "X11", "GTK")}
        rows = expand(self.catalog)
        capabilities = {row["id"]: row for row in self.catalog["capabilities"]}
        expected_modes = {"pacman", "nix-package", "nix-profile", "home-manager", "nix-run"}
        for identifier, (desktop, protocol, portal) in selected.items():
            environment = environments[identifier]
            self.assertEqual((desktop, protocol, portal),
                             tuple(environment[key] for key in ("desktop", "display", "portal")))
            self.assertEqual(environment["architectures"], ["amd64"])
            self.assertEqual(set(environment["installations"]), expected_modes)
            self.assertEqual(environment["session"], "OpenRC with elogind")
            self.assertEqual(environment["security"], "protected OpenRC vault service state")
            self.assertIn("100%, 150% and 200%", environment["scaling"])
            self.assertIn("mixed-scale", environment["scaling"])
            admitted = [row for row in rows if row["environment"] == identifier]
            self.assertEqual({(row["installation"], row["capability"]) for row in admitted},
                             {(mode, capability) for mode in expected_modes for capability in capabilities})
            for row in admitted:
                self.assertEqual(row["cases"], capabilities[row["capability"]]["cases"])
                self.assertEqual(row["tier"], capabilities[row["capability"]]["tier"])
                self.assertEqual(row["emulation_allowed"], row["tier"] == "installed-functional")

    def test_invalid_catalogs_fail_instead_of_dropping_obligations(self):
        mutations = [
            lambda c: c.update(format_version=2),
            lambda c: c["environments"][0].update(architectures=["unknown"]),
            lambda c: c["environments"][0].update(installations=["deb", "deb"]),
            lambda c: c["capabilities"][0].update(tier="fixture"),
            lambda c: c["capabilities"][0].update(issues=[]),
            lambda c: c["capabilities"][0].update(cases=[]),
            lambda c: c["environments"][0].update(portal=""),
            lambda c: c["architectures"].append({"id": "uncovered", "nix_system": "uncovered-linux"}),
            lambda c: c["installations"].append(copy.deepcopy(c["installations"][0])),
            lambda c: c["installations"][0].update(package_extension="../package"),
            lambda c: c["installations"][0].update(package_extension=""),
            lambda c: c["installations"][0].update(package_extension=c["installations"][1]["package_extension"]),
        ]
        for mutation in mutations:
            catalog = copy.deepcopy(self.catalog)
            mutation(catalog)
            with self.subTest(mutation=mutation), self.assertRaises(ValueError):
                expand(catalog)

    def test_command_emits_rows_and_rejects_unknown_catalog_version(self):
        script = Path(__file__).resolve().parents[2] / "linux_release" / "support_matrix.py"
        command = [sys.executable, "-m", "scripts.linux_release.support_matrix"]
        result = subprocess.run(command, cwd=script.parents[2], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout)["rows"], expand(self.catalog))
        with tempfile.TemporaryDirectory() as directory:
            bad = Path(directory) / "unsupported.json"
            bad.write_text('{"format_version": 0}', encoding="utf-8")
            result = subprocess.run([*command, "--catalog", str(bad)], cwd=script.parents[2],
                                    capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual(result.stdout, "")
        self.assertIn("unsupported", result.stderr)
