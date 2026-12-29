"""A redistributed Nix closure attributes every path to a licence and offers copyleft source."""

import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from license_expression import ExpressionError
from license_policy import GuestLicense, guest_license
from scripts.linux_release import nix_closure_notices as notices

SCRIPT = Path(notices.__file__)


def store(name, digit="0"):
    return f"/nix/store/{digit * 32}-{name}"


GLIBC = {"name": "glibc", "version": "2.42", "outputs": [store("glibc-2.42", "1"), store("glibc-2.42-bin", "2")],
         "licenses": [{"spdx": "LGPL-2.1-or-later", "name": "GNU Lesser General Public License v2.1 or later",
                       "free": True, "redistributable": True}],
         "homepage": "https://www.gnu.org/software/libc/",
         "sources": [{"store_path": store("glibc-2.42.tar.xz", "3"), "urls": ["mirror://gnu/glibc/glibc-2.42.tar.xz"],
                    "output_hash": "sha256-AAAA"}],
         "nixpkgs_position": "pkgs/development/libraries/glibc/common.nix:1"}
APPLICATION = {"name": "painted-wolf-code", "version": "1.0.2", "outputs": [store("painted-wolf-code-1.0.2", "4")],
               "licenses": [{"spdx": "Apache-2.0", "name": "Apache License 2.0", "free": True, "redistributable": True}],
               "homepage": None, "sources": [], "nixpkgs_position": None}


class ClosureNoticeTests(unittest.TestCase):
    def catalog(self, *packages):
        return {"format_version": 2, "nixpkgs_revision": "f" * 40, "application": APPLICATION["outputs"][0],
                "source_commit": "a" * 40, "packages": list(packages)}

    def test_each_path_has_its_licence_and_copyleft_paths_their_fixed_source(self):
        result = notices.attribute(self.catalog(GLIBC, APPLICATION),
                                   [APPLICATION["outputs"][0], GLIBC["outputs"][1]])
        by_path = {entry["store_path"]: entry for entry in result["paths"]}
        self.assertEqual(by_path[GLIBC["outputs"][1]]["corresponding_sources"], GLIBC["sources"])
        self.assertEqual(by_path[APPLICATION["outputs"][0]]["corresponding_sources"], [])
        self.assertEqual(result["nixpkgs_revision"], "f" * 40)

    def test_unknown_unlicensed_unfree_or_sourceless_copyleft_paths_refuse(self):
        unlicensed = {**GLIBC, "licenses": []}
        unfree = {**APPLICATION, "licenses": [{"spdx": None, "name": "Unfree", "free": False, "redistributable": False}]}
        sourceless = {**GLIBC, "sources": []}
        unhashed = {**GLIBC, "sources": [{**GLIBC["sources"][0], "output_hash": None}]}
        for packages, paths, message in (
                ((APPLICATION,), [GLIBC["outputs"][0]], "no described package"),
                ((unlicensed,), [GLIBC["outputs"][0]], "no licence"),
                ((unfree,), APPLICATION["outputs"], "not redistributable"),
                ((sourceless,), [GLIBC["outputs"][0]], "corresponding source"),
                ((unhashed,), [GLIBC["outputs"][0]], "corresponding source"),
                ((GLIBC,), ["/usr/lib/libc.so.6"], "invalid store path")):
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                notices.attribute(self.catalog(*packages), paths)

    def test_generated_data_retains_each_fixed_source(self):
        generated = {**GLIBC, "name": "generated-data", "sources": [*GLIBC["sources"],
                     {"store_path": store("pinned-recipes", "6"), "output_hash": "sha256-BBBB", "urls": []}]}
        result = notices.attribute(self.catalog(generated), generated["outputs"])
        self.assertEqual(result["paths"][0]["corresponding_sources"], generated["sources"])
        rendered = notices.markdown(result)
        for source in generated["sources"]:
            self.assertIn(source["store_path"], rendered)
        for invalid in (None, {}, [None], [{"store_path": None, "output_hash": "fixed"}],
                        [{"store_path": "/tmp/source", "output_hash": "fixed"}],
                        [*generated["sources"], {"store_path": store("unfixed"), "output_hash": None}]):
            with self.subTest(invalid=invalid), self.assertRaisesRegex(ValueError, "corresponding source"):
                notices.attribute(self.catalog({**generated, "sources": invalid}), generated["outputs"])

    def test_unfree_but_redistributable_packages_are_attributed(self):
        firmware = {**APPLICATION, "name": "firmware", "outputs": [store("firmware", "5")],
                    "licenses": [{"spdx": None, "name": "Redistributable firmware", "free": False,
                                  "redistributable": True}]}
        self.assertEqual(len(notices.attribute(self.catalog(firmware), firmware["outputs"])["paths"]), 1)

    def test_command_writes_json_markdown_and_the_source_list(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            generated = {**GLIBC, "sources": [*GLIBC["sources"],
                         {"store_path": store("pinned-recipes", "6"), "output_hash": "sha256-BBBB"}]}
            (root / "catalog.json").write_text(json.dumps(self.catalog(generated, APPLICATION)))
            (root / "store-paths").write_text("\n".join([APPLICATION["outputs"][0], *GLIBC["outputs"]]) + "\n")
            subprocess.run([sys.executable, "-I", str(SCRIPT), "--catalog", str(root / "catalog.json"),
                            "--store-paths", str(root / "store-paths"), "--out", str(root / "out")], check=True)
            self.assertEqual((root / "out/corresponding-sources").read_text(),
                             "".join(source["store_path"] + "\n" for source in generated["sources"]))
            self.assertIn("LGPL-2.1-or-later", (root / "out/CLOSURE-NOTICES.md").read_text())
            self.assertEqual(len(json.loads((root / "out/closure-notices.json").read_text())["paths"]), 3)
            (root / "store-paths").write_text(store("unknown") + "\n")
            failed = subprocess.run([sys.executable, "-I", str(SCRIPT), "--catalog", str(root / "catalog.json"),
                                     "--store-paths", str(root / "store-paths"), "--out", str(root / "again")],
                                    capture_output=True, text=True)
            self.assertEqual(failed.returncode, 1)
            self.assertFalse((root / "again").exists())


class ClosureNoticeCommandTests(unittest.TestCase):
    def test_main_writes_outputs_and_refuses_without_creating_them(self):
        from unittest.mock import patch
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            catalog = {"format_version": 2, "nixpkgs_revision": "f" * 40, "application": APPLICATION["outputs"][0],
                       "source_commit": None, "packages": [GLIBC, APPLICATION]}
            (root / "catalog.json").write_text(json.dumps(catalog))
            (root / "paths").write_text(GLIBC["outputs"][0] + "\n")
            arguments = ["notices", "--catalog", str(root / "catalog.json"), "--store-paths", str(root / "paths")]
            with patch.object(sys, "argv", arguments + ["--out", str(root / "out")]):
                self.assertEqual(notices.main(), 0)
            self.assertIn("glibc 2.42", (root / "out/CLOSURE-NOTICES.md").read_text())
            (root / "paths").write_text(store("missing") + "\n")
            with patch.object(sys, "argv", arguments + ["--out", str(root / "refused")]):
                self.assertEqual(notices.main(), 1)
            self.assertFalse((root / "refused").exists())
        with self.assertRaisesRegex(ValueError, "unsupported format"):
            notices.attribute({"format_version": 3, "packages": []}, [])


class LicensePolicyAliasDecisionTests(unittest.TestCase):
    def _assert_notice_source_requirement(self, expression: str, *, requires_source: bool) -> None:
        base = {**APPLICATION, "name": "fixture", "outputs": [store("fixture", "7")],
                "licenses": [{"spdx": expression, "name": expression, "free": True, "redistributable": True}]}
        catalog_of = lambda pkg: {"format_version": 2, "nixpkgs_revision": "f" * 40,
                                  "application": APPLICATION["outputs"][0], "source_commit": "a" * 40,
                                  "packages": [pkg]}
        sourceless = {**base, "sources": []}
        with_source = {**base, "sources": GLIBC["sources"]}
        # Admitted control with fixed source always succeeds and records source iff required.
        admitted = notices.attribute(catalog_of(with_source), with_source["outputs"])
        self.assertEqual(admitted["paths"][0]["corresponding_sources"], GLIBC["sources"] if requires_source else [])
        if requires_source:
            with self.assertRaises(ValueError):
                notices.attribute(catalog_of(sourceless), sourceless["outputs"])
        else:
            out = notices.attribute(catalog_of(sourceless), sourceless["outputs"])
            self.assertEqual(out["paths"][0]["corresponding_sources"], [])

    def test_canonical_and_legacy_aliases_yield_equivalent_decisions(self):
        paired = (
            # GNU GPL, LGPL, AGPL canonical vs legacy / plus spellings
            ("GPL-2.0-only", "GPL-2.0", GuestLicense.REFUSED, True),
            ("GPL-2.0-or-later", "GPL-2.0+", GuestLicense.REFUSED, True),
            ("GPL-3.0-only", "GPL-3.0", GuestLicense.REFUSED, True),
            ("LGPL-2.1-only", "LGPL-2.1", GuestLicense.LGPL_SOURCE, True),
            ("LGPL-2.1-or-later", "LGPL-2.1+", GuestLicense.LGPL_SOURCE, True),
            ("LGPL-3.0-only", "LGPL-3.0", GuestLicense.LGPL_SOURCE, True),
            ("AGPL-3.0-only", "AGPL-3.0", GuestLicense.REFUSED, True),
            ("AGPL-3.0-or-later", "AGPL-3.0+", GuestLicense.REFUSED, True),
            # WITH exception expressions
            ("GPL-2.0-only WITH Classpath-exception-2.0", "GPL-2.0 WITH Classpath-exception-2.0", GuestLicense.REFUSED, True),
            ("LGPL-2.1-only WITH GCC-exception-3.1", "LGPL-2.1+ WITH GCC-exception-3.1", GuestLicense.LGPL_SOURCE, True),
            # Mixed AND / OR expressions (restricted and unrestricted)
            ("MIT AND GPL-2.0-only", "MIT AND GPL-2.0", GuestLicense.REFUSED, True),
            ("MIT AND LGPL-2.1-only", "MIT AND LGPL-2.1+", GuestLicense.LGPL_SOURCE, True),
            ("MIT OR GPL-2.0-only", "MIT OR GPL-2.0", GuestLicense.ALLOWED, False),
            ("LGPL-2.1-only OR GPL-2.0-only", "LGPL-2.1 OR GPL-2.0", GuestLicense.LGPL_SOURCE, True),
            ("GPL-2.0-only OR AGPL-3.0-only", "GPL-2.0 OR AGPL-3.0", GuestLicense.REFUSED, True),
        )
        for canonical, legacy, want_guest, want_source in paired:
            for expr in (canonical, legacy):
                with self.subTest(expr=expr):
                    got = guest_license({"name": "pkg", "version": "1.0", "license": expr}, [])
                    self.assertEqual(got, want_guest)
                    self._assert_notice_source_requirement(expr, requires_source=want_source)

    def test_non_gnu_distinction_and_lock_override_mismatch(self):
        # Permissive non-GNU vs Blue Oak weak copyleft non-GNU distinction.
        for expr, want_source in (
            ("MIT", False),
            ("Apache-2.0", False),
            ("Apache-2.0 WITH LLVM-exception", False),
            ("MPL-2.0", True),
            ("EPL-2.0", True),
        ):
            with self.subTest(non_gnu=expr):
                self.assertEqual(guest_license({"name": "pkg", "version": "1.0", "license": expr}, []),
                                 GuestLicense.ALLOWED)
                self._assert_notice_source_requirement(expr, requires_source=want_source)

        # Matching lock spdx override applies equally for canonical and legacy spellings.
        for spdx, want in (("GPL-2.0-only", GuestLicense.REFUSED), ("GPL-2.0", GuestLicense.REFUSED),
                           ("LGPL-2.1-or-later", GuestLicense.LGPL_SOURCE), ("LGPL-2.1+", GuestLicense.LGPL_SOURCE)):
            with self.subTest(lock_spdx=spdx):
                dist = {"name": "pkg", "version": "1.0", "license": "declared"}
                locked = [{"name": "pkg", "version": "1.0", "license": "declared", "spdx": spdx}]
                self.assertEqual(guest_license(dist, locked), want)

        # Lock mismatch refuses whereas the identical matching-lock control succeeds.
        locked_row = [{"name": "pkg", "version": "1.0", "license": "LGPL-2.1-only", "spdx": "LGPL-2.1-only"}]
        self.assertEqual(guest_license({"name": "pkg", "version": "1.0", "license": "LGPL-2.1-only"}, locked_row),
                         GuestLicense.LGPL_SOURCE)
        with self.assertRaises(ValueError):
            guest_license({"name": "pkg", "version": "1.0", "license": "MIT"}, locked_row)

        # Blank and invalid SPDX expressions refuse with typed exceptions.
        with self.assertRaises(ValueError):
            guest_license({"name": "pkg", "version": "1.0", "license": "   "}, [])
        with self.assertRaises(ExpressionError):
            guest_license({"name": "pkg", "version": "1.0", "license": "Not-A-Real-License-1.0"}, [])


class EngineNoticeProgramListTests(unittest.TestCase):
    def test_nix_notices_shares_engine_go_program_list(self):
        nix_dir = Path(__file__).resolve().parents[3] / "packaging/nix"
        shared = nix_dir / "engine-packages.nix"
        self.assertTrue(shared.is_file(), "packaging/nix/engine-packages.nix must exist as the shared Go program list")
        shared_text = shared.read_text()
        for program in ("cmd/lycaon", "cmd/pw-logs", "cmd/pw-vault-identity", "cmd/pw-launch", "cmd/pw-launch-entry"):
            self.assertIn(f'"{program}"', shared_text)
        engine_text = (nix_dir / "engine.nix").read_text()
        notices_text = (nix_dir / "notices.nix").read_text()
        self.assertIn("import ./engine-packages.nix", engine_text)
        self.assertIn("import ./engine-packages.nix", notices_text)
        self.assertNotIn("packages=(./cmd/lycaon ./cmd/pw-logs ./cmd/pw-vault-identity)", notices_text)


if __name__ == "__main__":
    unittest.main()
