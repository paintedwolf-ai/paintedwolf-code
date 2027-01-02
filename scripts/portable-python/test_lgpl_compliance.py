"""Verify shipped correspondence, reconciliation, and relink artifacts."""

import contextlib
import io
import json
from pathlib import Path
import runpy
import sys
import tempfile
import unittest
from unittest.mock import patch
import zipfile

from image_assets import write_third_party_notices
from test_build_image import package_spec, sha, source_spec, tar_fixture, wheel_fixture
from test_image_assets import SAMPLE_FPDF_IMAGE_PARSING


BUILDER = Path(__file__).with_name("build-lgpl-compliance-pack.py")
LGPL = "LGPL-3.0-only"


class LGPLComplianceTests(unittest.TestCase):
    def test_pack_reconciles_and_supports_relinking(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cache = root / "cache"
            wheels = cache / "packages"
            wheels.mkdir(parents=True)
            fpdf = wheel_fixture(wheels / "fpdf2.whl", {
                "fpdf/output.py": 'producer=getattr(fpdf, "producer", None),\n',
                "fpdf/unchanged": "untouched",
            })
            pygal = wheel_fixture(wheels / "pygal.whl", {
                "pygal/svg.py": "'Generated with pygal %s' % version\n",
            })
            fonts = [{
                "family": "Fixture", "style": "Regular", "license": "OFL-1.1",
                "image_path": "packages/fonts/fixture.ttf", "license_path": "packages/fonts/LICENSE",
                "guest_path": "/packages/fonts/fixture.ttf", "source_url": "urn:fixture:font",
            }]
            distributions = [
                {**package_spec(name, "wheel", **source_spec(wheel)),
                 "license": LGPL, "dist_info_path": f"packages/{name}-1.0.dist-info"}
                for name, wheel in [("fpdf2", fpdf), ("pygal", pygal)]
            ]
            distributions.append({
                **package_spec("fixture", "wheel"), "public": False,
                "source_url": "urn:fixture:package", "dist_info_path": "packages/fixture-1.0.dist-info",
            })
            lgpl_sources = []
            for name in ("fpdf2", "pygal"):
                prefix = f"{name}-1.0/"
                contents = {
                    prefix: None, prefix + "COPYING": b"Copyright Fixture A\n",
                    prefix + "PKG-INFO": b"Copyright Fixture B\n",
                }
                if name == "fpdf2":
                    contents[prefix + "fpdf/image_parsing.py"] = SAMPLE_FPDF_IMAGE_PARSING.encode()
                source = tar_fixture(root / f"{name}.tar.gz", contents)
                lgpl_sources.append({
                    "distribution": name, "version": "1.0", "license": LGPL,
                    "sdist_url": source.as_uri(), "sdist_filename": source.name, "sdist_sha256": sha(source),
                })
            image = root / "image"
            for package in distributions:
                (image / package["dist_info_path"]).mkdir(parents=True)
            for key in ("image_path", "license_path"):
                target = image / fonts[0][key]
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_bytes(b"fixture")
            (image / "image-manifest.json").write_text(json.dumps({
                "image_id": "fixture", "bundled_fonts": fonts, "distributions": distributions,
            }))
            write_third_party_notices(image, distributions, fonts)
            lock = root / "lock.json"
            lock.write_text(json.dumps({"distributions": distributions, "lgpl_sources": lgpl_sources}))
            selection = root / "bundled.yaml"
            selection.write_text("schema_version: fixture\n")
            out = root / "compliance"
            out.mkdir()
            (out / "old").write_text("old")
            with (patch.object(sys, "argv", [
                str(BUILDER), "--lock", str(lock), "--cache-dir", str(cache), "--out-dir", str(out),
                "--reconcile-image", str(image), "--relink-demo-dir", str(root / "relink"),
                "--relink-marker", "TEST-MARK", "--bundled-manifest", str(selection),
            ]), contextlib.redirect_stdout(io.StringIO())):
                runpy.run_path(str(BUILDER), run_name="__main__")
            self.assertFalse((out / "old").exists())
            report = json.loads((out / "compliance-manifest.json").read_text())
            reconciliation = report["reconciliation"]
            self.assertTrue(reconciliation["reconciled"])
            self.assertEqual(reconciliation["distribution_count"], 3)
            self.assertEqual(reconciliation["supporting_count"], 1)
            self.assertEqual(reconciliation["bundled_font_count"], 1)
            self.assertEqual(report["lgpl_libraries"][0]["copyright_notices"], ["Copyright Fixture A", "Copyright Fixture B"])
            diff = out / report["lgpl_libraries"][0]["exported_patch"]
            self.assertIn("_PW_FPDF_URL_DISABLED_MSG", diff.read_text())
            self.assertIn(f"{sha(diff)}  patches/fpdf2-image_parsing.patch", (out / "SHA256SUMS").read_text())
            self.assertEqual((out / "build-scripts/bundled-manifest.yaml").read_bytes(), selection.read_bytes())
            self.assertEqual((out / "build-scripts/lock.json").read_bytes(), lock.read_bytes())
            for rel in (
                "build-scripts/standalone-kit.json",
                "build-scripts/ci_policy/__init__.py",
                "build-scripts/ci_policy/download.py",
            ):
                packaged = out / rel
                self.assertTrue(packaged.is_file(), f"missing {rel} in compliance pack")
                self.assertIn(f"{sha(packaged)}  {rel}", (out / "SHA256SUMS").read_text())
            self.assertEqual((out / "THIRD_PARTY_NOTICES.txt").read_bytes(), (image / "THIRD_PARTY_NOTICES.txt").read_bytes())
            self.assertIn("Complete corresponding source archives", (out / "THIRD_PARTY_NOTICES.txt").read_text())

            manifest_text = (out / "compliance-manifest.json").read_text()
            self.assertNotIn("/Users/", manifest_text)
            self.assertNotIn("/home/", manifest_text)
            self.assertNotIn(str(root), manifest_text)

            relink = report["relink_demo"]
            self.assertEqual(relink["marker"], "TEST-MARK")
            self.assertEqual(relink["modified_lock"], "lock-relinked.json")
            self.assertEqual(relink["modified_cache"], "cache")
            relink_dir = root / "relink"
            rebuilt_lock = json.loads((relink_dir / relink["modified_lock"]).read_text())
            for name, member in [("fpdf2", "fpdf/output.py"), ("pygal", "pygal/svg.py")]:
                rebuilt = next(d for d in rebuilt_lock["distributions"] if d["name"] == name)
                wheel = relink_dir / relink["modified_cache"] / "packages" / rebuilt["filename"]
                self.assertEqual(rebuilt["source_sha256"], sha(wheel))
                with zipfile.ZipFile(wheel) as mod:
                    self.assertIn(b"TEST-MARK", mod.read(member))
                    self.assertNotIn(b"TEST-MARK", (wheels / f"{name}.whl").read_bytes())

    def test_reconciliation_and_source_hash_fail_closed(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            compliance = runpy.run_path(str(BUILDER))
            with self.assertRaisesRegex(RuntimeError, "Missing image-manifest"):
                compliance["reconcile_staged_image"](root)
            manifest = {"distributions": []}
            (root / "image-manifest.json").write_text(json.dumps(manifest))
            with self.assertRaisesRegex(RuntimeError, "Missing THIRD_PARTY"):
                compliance["reconcile_staged_image"](root)
            (root / "THIRD_PARTY_NOTICES.txt").write_text("Fixture")
            (root / "packages/untracked.dist-info").mkdir(parents=True)
            with self.assertRaisesRegex(RuntimeError, ".dist-info mismatch"):
                compliance["reconcile_staged_image"](root)
            empty_tar = tar_fixture(root / "missing-license.tar.gz", {"distribution-1.0/file.py": b"pass"})
            with self.assertRaisesRegex(RuntimeError, "No LICENSE"):
                compliance["extract_license_and_copyright"](empty_tar, root / "unpacked")
            with self.assertRaisesRegex(RuntimeError, "image_parsing.py not found"):
                compliance["export_fpdf2_patch"](empty_tar, root / "fpdf.patch")
            destination = root / "cache/digest.tgz"
            with self.assertRaisesRegex(RuntimeError, "SHA-256 mismatch"):
                compliance["download_verified"](empty_tar.as_uri(), destination, "0" * 64)
            self.assertFalse(destination.exists())

    def test_pack_rejects_mismatched_or_repeated_lgpl_sources_before_writing(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cache = root / "cache"
            base_distributions = [
                {**package_spec("fpdf2", "wheel"), "license": LGPL},
                {**package_spec("pygal", "wheel"), "license": LGPL},
                {**package_spec("fixture", "wheel"), "public": False},
            ]
            base_sources = [
                {"distribution": "fpdf2", "version": "1.0", "license": LGPL,
                 "sdist_url": "file:///unused-fpdf2.tar.gz", "sdist_filename": "fpdf2.tar.gz", "sdist_sha256": "0" * 64},
                {"distribution": "pygal", "version": "1.0", "license": LGPL,
                 "sdist_url": "file:///unused-pygal.tar.gz", "sdist_filename": "pygal.tar.gz", "sdist_sha256": "0" * 64},
            ]
            cases = [
                ("missing source row", base_distributions, base_sources[:1], "missing lgpl_sources"),
                ("version mismatch", base_distributions, [base_sources[0], {**base_sources[1], "version": "2.0"}], "missing lgpl_sources"),
                ("extra source row", base_distributions, [*base_sources, {**base_sources[1], "distribution": "extra"}], "extra lgpl_sources"),
                ("repeated source row", base_distributions, [*base_sources, dict(base_sources[0])], "duplicate lgpl_sources"),
                ("repeated distribution row", [*base_distributions, dict(base_distributions[0])], base_sources, "duplicate LGPL distributions"),
            ]
            for label, dists, sources, pattern in cases:
                with self.subTest(label=label):
                    lock = root / f"{label.replace(' ', '-')}.json"
                    lock.write_text(json.dumps({"distributions": dists, "lgpl_sources": sources}))
                    out = root / f"out-{label.replace(' ', '-')}"
                    out.mkdir()
                    sentinel = out / "keep"
                    sentinel.write_text("untouched")
                    with (patch.object(sys, "argv", [
                        str(BUILDER), "--lock", str(lock), "--cache-dir", str(cache), "--out-dir", str(out),
                    ]), contextlib.redirect_stdout(io.StringIO())):
                        with self.assertRaisesRegex(RuntimeError, pattern):
                            runpy.run_path(str(BUILDER), run_name="__main__")
                    self.assertEqual(sentinel.read_text(), "untouched")
                    self.assertFalse((out / "compliance-manifest.json").exists())

    def test_reconcile_rejects_staged_lgpl_version_differing_from_supplied_sources(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            cache = root / "cache"
            wheels = cache / "packages"
            wheels.mkdir(parents=True)
            fpdf = wheel_fixture(wheels / "fpdf2.whl", {
                "fpdf/output.py": 'producer=getattr(fpdf, "producer", None),\n',
            })
            pygal = wheel_fixture(wheels / "pygal.whl", {
                "pygal/svg.py": "'Generated with pygal %s' % version\n",
            })
            staged_distributions = [
                {**package_spec("fpdf2", "wheel", **source_spec(fpdf)),
                 "license": LGPL, "dist_info_path": "packages/fpdf2-1.0.dist-info"},
                {**package_spec("pygal", "wheel", **source_spec(pygal)),
                 "license": LGPL, "dist_info_path": "packages/pygal-1.0.dist-info"},
            ]
            # Lock and sources are internally consistent on pygal 2.0, while staged image has pygal 1.0.
            lock_distributions = [
                dict(staged_distributions[0]),
                {**staged_distributions[1], "version": "2.0", "dist_info_path": "packages/pygal-2.0.dist-info"},
            ]
            lgpl_sources = []
            for name, ver in (("fpdf2", "1.0"), ("pygal", "2.0")):
                prefix = f"{name}-{ver}/"
                contents = {prefix: None, prefix + "COPYING": b"Copyright Fixture A\n"}
                if name == "fpdf2":
                    contents[prefix + "fpdf/image_parsing.py"] = SAMPLE_FPDF_IMAGE_PARSING.encode()
                source = tar_fixture(root / f"{name}-{ver}.tar.gz", contents)
                lgpl_sources.append({
                    "distribution": name, "version": ver, "license": LGPL,
                    "sdist_url": source.as_uri(), "sdist_filename": source.name, "sdist_sha256": sha(source),
                })
            image = root / "image"
            for package in staged_distributions:
                (image / package["dist_info_path"]).mkdir(parents=True)
            (image / "image-manifest.json").write_text(json.dumps({
                "image_id": "fixture", "bundled_fonts": [], "distributions": staged_distributions,
            }))
            write_third_party_notices(image, staged_distributions, [])
            lock = root / "lock.json"
            lock.write_text(json.dumps({"distributions": lock_distributions, "lgpl_sources": lgpl_sources}))
            out = root / "compliance"
            with (patch.object(sys, "argv", [
                str(BUILDER), "--lock", str(lock), "--cache-dir", str(cache), "--out-dir", str(out),
                "--reconcile-image", str(image),
            ]), contextlib.redirect_stdout(io.StringIO())):
                with self.assertRaisesRegex(RuntimeError, "LGPL|source|staged"):
                    runpy.run_path(str(BUILDER), run_name="__main__")
