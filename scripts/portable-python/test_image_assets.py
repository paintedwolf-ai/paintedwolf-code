#!/usr/bin/env python3
"""Unit tests for scripts/portable-python/image_assets.py WASI patches."""

from __future__ import annotations

import hashlib
import base64
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest.mock import patch

from image_assets import (
    STANDALONE_MARKER,
    apply_wasi_package_patches,
    resolve_builder_layout,
    write_standalone_marker,
    write_third_party_notices,
)


def _record_hash(path: Path) -> tuple[str, int]:
    data = path.read_bytes()
    digest = base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=").decode("ascii")
    return f"sha256={digest}", len(data)


SAMPLE_FPDF_IMAGE_PARSING = """\
import http.client
import ipaddress
from typing import Any
from urllib.parse import urlsplit
from urllib.request import (
    HTTPHandler,
    HTTPRedirectHandler,
    HTTPSHandler,
    ProxyHandler,
    Request,
    build_opener,
)

class ResourceAccessPolicy:
    REMOTE_PUBLIC = 1
    REMOTE_PRIVATE = 2

class FPDFResourceAccessError(Exception):
    pass

def _validate_remote_url_access(
    url: str,
    resource_access_policy: ResourceAccessPolicy,
) -> tuple[ipaddress.IPv4Address | ipaddress.IPv6Address, ...]:
    parsed_url = urlsplit(url)
    raise AssertionError("should never reach DNS/network validation")

class _PinnedRemoteHTTPConnection(http.client.HTTPConnection):
    pass

class _PinnedRemoteHTTPSConnection(
    _PinnedRemoteHTTPConnection, http.client.HTTPSConnection
):
    pass

def _build_remote_resource_opener(
    resource_access_policy: ResourceAccessPolicy,
    pinned_addresses_by_url: dict[
        str, tuple[ipaddress.IPv4Address | ipaddress.IPv6Address, ...]
    ],
) -> Any:
    return build_opener()
"""


class TestImageAssetsFpdfPatch(unittest.TestCase):
    def test_fpdf_patch_refuses_urls_without_http_downgrade(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            pkg_root = Path(td)
            fpdf_dir = pkg_root / "fpdf"
            dist_info = pkg_root / "fpdf2-2.9.0.dist-info"
            fpdf_dir.mkdir()
            dist_info.mkdir()

            target = fpdf_dir / "image_parsing.py"
            target.write_text(SAMPLE_FPDF_IMAGE_PARSING, encoding="utf-8")
            (dist_info / "RECORD").write_text("fpdf/image_parsing.py,sha256=old,1\n", encoding="utf-8")

            patches = apply_wasi_package_patches(pkg_root, _record_hash)
            self.assertEqual(len(patches), 1)
            self.assertEqual(patches[0]["target"], "packages/fpdf/image_parsing.py")

            patched = target.read_text(encoding="utf-8")
            self.assertNotIn("HTTPSHandler = HTTPHandler", patched)
            self.assertNotIn("http.client.HTTPSConnection", patched)
            self.assertNotIn("getattr(http.client, \"HTTPSConnection\", http.client.HTTPConnection)", patched)
            self.assertIn("_PW_FPDF_URL_DISABLED_MSG", patched)

            # Execute patched module in a namespace and verify both http:// and https:// are refused.
            ns: dict[str, object] = {}
            exec(compile(patched, str(target), "exec"), ns)
            err_cls = ns["FPDFResourceAccessError"]
            validate = ns["_validate_remote_url_access"]
            opener = ns["_build_remote_resource_opener"]

            for url in ("https://example.com/pic.png", "http://example.com/pic.png"):
                with self.assertRaises(err_cls) as ctx:  # type: ignore[arg-type]
                    validate(url, ns["ResourceAccessPolicy"])  # type: ignore[operator]
                self.assertIn("disabled in Portable Python", str(ctx.exception))

            with self.assertRaises(err_cls) as ctx:  # type: ignore[arg-type]
                opener(ns["ResourceAccessPolicy"], {})  # type: ignore[operator]
            self.assertIn("disabled in Portable Python", str(ctx.exception))

            # Verify RECORD was refreshed with the new SHA-256.
            new_h, new_sz = _record_hash(target)
            rec = (dist_info / "RECORD").read_text(encoding="utf-8")
            self.assertIn(f"fpdf/image_parsing.py,{new_h},{new_sz}", rec)

    def test_pyjwt_xlrd_and_icalendar_wasi_patches(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            pkg_root = Path(td)
            # PyJWT fixture
            (pkg_root / "jwt").mkdir()
            (pkg_root / "pyjwt-2.15.1.dist-info").mkdir()
            jwks = pkg_root / "jwt" / "jwks_client.py"
            jwks.write_text(
                "import urllib.request\nfrom ssl import SSLContext\nfrom typing import Any\n"
                "class _NoRedirectHandler: pass\n"
                "class PyJWKClientConnectionError(Exception): pass\n"
                "class C:\n"
                "    ssl_context = None\n"
                "    def fetch_data(self):\n"
                "        try:\n"
                "            handlers: list[Any] = [_NoRedirectHandler()]\n"
                "            if self.ssl_context is not None:\n"
                "                handlers.append(urllib.request.HTTPSHandler(context=self.ssl_context))\n"
                "        except Exception:\n"
                "            raise\n",
                encoding="utf-8",
            )
            (pkg_root / "pyjwt-2.15.1.dist-info" / "RECORD").write_text("jwt/jwks_client.py,sha256=old,1\n", encoding="utf-8")

            # xlrd fixture
            (pkg_root / "xlrd").mkdir()
            (pkg_root / "xlrd-2.0.2.dist-info").mkdir()
            book = pkg_root / "xlrd" / "book.py"
            book.write_text(
                "DEBUG = 0\n\nimport mmap\n\nclass Book:\n    def open(self, use_mmap=True):\n        self.use_mmap = use_mmap\n",
                encoding="utf-8",
            )
            (pkg_root / "xlrd-2.0.2.dist-info" / "RECORD").write_text("xlrd/book.py,sha256=old,1\n", encoding="utf-8")

            # icalendar fixture
            (pkg_root / "icalendar").mkdir()
            (pkg_root / "icalendar-7.3.2.dist-info").mkdir()
            ical = pkg_root / "icalendar" / "__init__.py"
            ical.write_text("from icalendar.cal import Calendar\n", encoding="utf-8")
            (pkg_root / "icalendar-7.3.2.dist-info" / "RECORD").write_text("icalendar/__init__.py,sha256=old,1\n", encoding="utf-8")

            patches = apply_wasi_package_patches(pkg_root, _record_hash)
            targets = {p["target"] for p in patches}
            self.assertEqual(
                targets,
                {
                    "packages/jwt/jwks_client.py",
                    "packages/xlrd/book.py",
                    "packages/icalendar/__init__.py",
                },
            )
            self.assertIn("except ImportError:\n    SSLContext = object", jwks.read_text(encoding="utf-8"))
            self.assertIn("PyJWKClientConnectionError(", jwks.read_text(encoding="utf-8"))
            self.assertIn("self.use_mmap = bool(use_mmap and mmap is not None)", book.read_text(encoding="utf-8"))
            self.assertTrue(ical.read_text(encoding="utf-8").startswith("import dateutil.tz as _pw_dateutil_tz"))

            # Execute patched jwks_client and xlrd.book with ssl and mmap absent.
            with patch.dict(sys.modules, {"ssl": None, "mmap": None}):
                ns_jwks: dict = {}
                exec(compile(jwks.read_text(encoding="utf-8"), str(jwks), "exec"), ns_jwks)
                self.assertIs(ns_jwks["SSLContext"], object)
                ns_book: dict = {}
                exec(compile(book.read_text(encoding="utf-8"), str(book), "exec"), ns_book)
                b = ns_book["Book"]()
                b.open(use_mmap=True)
                self.assertFalse(b.use_mmap)

    def test_resolve_builder_layout_enforces_standalone_marker_and_module_origin(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td).resolve()
            kit = root / "custom-kit"
            kit.mkdir()
            write_standalone_marker(kit)
            saved_path = list(sys.path)
            mod_prefix = "_pw_layout_test_pkg"
            try:
                layout = resolve_builder_layout(kit)
                self.assertTrue(layout.standalone)
                self.assertEqual(layout.policy_dir, kit)

                with self.assertRaises(ModuleNotFoundError):
                    layout.load_module(f"{mod_prefix}.sub")

                pkg_dir = kit / mod_prefix
                pkg_dir.mkdir()
                (pkg_dir / "__init__.py").write_text("", encoding="utf-8")
                with self.assertRaises(ModuleNotFoundError):
                    layout.load_module(f"{mod_prefix}.sub")

                (pkg_dir / "sub.py").write_text("VALUE = 42\n", encoding="utf-8")
                loaded = layout.load_module(f"{mod_prefix}.sub")
                self.assertEqual(loaded.VALUE, 42)
                self.assertEqual(Path(loaded.__file__).resolve(), (pkg_dir / "sub.py").resolve())

                (pkg_dir / "shadow.py").write_text("VALUE = 1\n", encoding="utf-8")
                foreign = types.ModuleType(f"{mod_prefix}.shadow")
                foreign.__file__ = str(root / "foreign.py")
                sys.modules[f"{mod_prefix}.shadow"] = foreign
                with self.assertRaises(ImportError):
                    layout.load_module(f"{mod_prefix}.shadow")

                (kit / STANDALONE_MARKER).write_text('{"layout": "other"}\n', encoding="utf-8")
                with self.assertRaises(ValueError):
                    resolve_builder_layout(kit)

                with self.assertRaises(FileNotFoundError):
                    resolve_builder_layout(Path("/"))
            finally:
                sys.path[:] = saved_path
                for name in list(sys.modules):
                    if name == mod_prefix or name.startswith(f"{mod_prefix}."):
                        sys.modules.pop(name, None)


class TestThirdPartyNoticesSourceControls(unittest.TestCase):
    def _synthetic_interpreter(self) -> dict[str, object]:
        return {
            "version": "3.99.1",
            "wasi_sdk": "99.0",
            "builtin_extensions": {
                "zlib": "9.1.0",
                "bzip2": "9.2.0",
                "sqlite3": "9.3.0",
                "libjpeg": "9z",
                "libxml2": "9.4.0",
                "libxslt": "9.5.0",
                "pillow": "9.6.0",
                "lxml": "9.7.0",
                "regex": "9.8.0",
                "numpy": "9.9.0",
                "pandas": "9.10.0",
            },
        }

    def _dist(self, name: str, version: str) -> dict[str, object]:
        return {
            "name": name,
            "normalized_name": name.lower(),
            "version": version,
            "license": "MIT",
            "public": True,
            "source_url": f"https://example.invalid/{name.lower()}-{version}.whl",
        }

    def test_notices_track_interpreter_sdk_and_builtin_metadata_dynamically(self) -> None:
        interp = self._synthetic_interpreter()
        dists = [self._dist("Pillow", "9.6.0"), self._dist("PyYAML", "8.0.0")]
        with tempfile.TemporaryDirectory() as td:
            rel = write_third_party_notices(Path(td), dists, [], locked=dists, interpreter=interp)
            text = (Path(td) / rel).read_text(encoding="utf-8")

        header = "Interpreter & Built-in WASI Native Components:"
        footer = "Bundled Python Distributions:"
        self.assertIn(header, text)
        self.assertIn(footer, text)
        section = text.split(header, 1)[1].split(footer, 1)[0]
        bullets = [line for line in section.splitlines() if line.startswith("- ")]

        expected_prefixes = (
            "- CPython 3.99.1 (PSF-2.0)",
            "- WASI-SDK 99.0 / wasi-libc",
            "- zlib 9.1.0 ",
            "- bzip2 9.2.0 ",
            "- SQLite3 9.3.0 ",
            "- libjpeg (IJG) 9z ",
            "- libxml2 9.4.0 & libxslt 9.5.0 ",
            "- Pillow 9.6.0 built-in PIL._imaging",
            "- lxml 9.7.0 built-in lxml.etree",
            "- regex 9.8.0 built-in regex._regex",
            "- NumPy 9.9.0 built-in WASI",
            "- pandas 9.10.0 built-in WASI",
        )
        self.assertEqual(len(bullets), len(expected_prefixes))
        for prefix in expected_prefixes:
            matches = [line for line in bullets if line.startswith(prefix)]
            self.assertEqual(len(matches), 1, f"expected exactly one notice line starting with {prefix!r}, got {matches!r}")

    def test_missing_duplicated_and_wrong_version_source_controls_fail_closed(self) -> None:
        interp = self._synthetic_interpreter()
        base_dist = self._dist("PyYAML", "8.0.0")
        pillow_dist = self._dist("Pillow", "9.6.0")

        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            # Missing interpreter version, SDK, or builtin key.
            bad_no_ver = {**interp, "version": ""}
            bad_no_sdk = {**interp, "wasi_sdk": ""}
            bad_missing_builtin = {
                **interp,
                "builtin_extensions": {k: v for k, v in interp["builtin_extensions"].items() if k != "zlib"},
            }
            for label, bad_interp in (
                ("missing_version", bad_no_ver),
                ("missing_wasi_sdk", bad_no_sdk),
                ("missing_builtin", bad_missing_builtin),
            ):
                with self.subTest(case=label), self.assertRaises(ValueError):
                    write_third_party_notices(root, [base_dist], [], locked=[base_dist], interpreter=bad_interp)

            # Missing distribution in lock, duplicated manifest/lock, wrong version vs lock, wrong version vs builtin.
            for label, m_dists, l_dists in (
                ("missing_from_lock", [base_dist], [pillow_dist]),
                ("duplicate_manifest", [base_dist, base_dist], [base_dist]),
                ("duplicate_lock", [base_dist], [base_dist, base_dist]),
                ("wrong_version_vs_lock", [self._dist("PyYAML", "8.0.1")], [base_dist]),
                ("wrong_version_vs_builtin", [self._dist("Pillow", "9.6.1")], [self._dist("Pillow", "9.6.1")]),
            ):
                with self.subTest(case=label), self.assertRaises(ValueError):
                    write_third_party_notices(root, m_dists, [], locked=l_dists, interpreter=interp)

    def test_notices_with_repo_lock_metadata_without_duplicating_literals(self) -> None:
        import json

        lock_path = Path(__file__).resolve().with_name("lock.json")
        lock = json.loads(lock_path.read_text(encoding="utf-8"))
        interp = lock["interpreter"]
        with tempfile.TemporaryDirectory() as td:
            rel = write_third_party_notices(
                Path(td),
                lock["distributions"],
                [],
                locked=lock["distributions"],
                interpreter=interp,
            )
            text = (Path(td) / rel).read_text(encoding="utf-8")
        self.assertIn(f"- CPython {interp['version']} (PSF-2.0)", text)
        self.assertIn(f"- WASI-SDK {interp['wasi_sdk']} / wasi-libc", text)
        for ext_ver in interp["builtin_extensions"].values():
            self.assertIn(ext_ver, text)


if __name__ == "__main__":
    unittest.main()
