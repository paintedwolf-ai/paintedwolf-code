"""Asset bundling, third-party notices, and auditable WASI package patches
for scripts/portable-python/build-image.py.
"""

from __future__ import annotations

from dataclasses import dataclass
import importlib
import json
import sys
import tarfile
from pathlib import Path
from typing import Any, Callable

STANDALONE_MARKER = "standalone-kit.json"
STANDALONE_LAYOUT = {"layout": "standalone"}


def _has_local_module(root: Path, module_name: str) -> bool:
    parts = module_name.split(".")
    for i in range(1, len(parts)):
        if not (root.joinpath(*parts[:i]) / "__init__.py").is_file():
            return False
    target = root.joinpath(*parts)
    return (target / "__init__.py").is_file() or target.with_suffix(".py").is_file()


@dataclass(frozen=True)
class BuilderLayout:
    script_dir: Path
    standalone: bool
    policy_dir: Path

    def load_module(self, module_name: str) -> Any:
        if self.standalone:
            root = self.script_dir
            if not _has_local_module(root, module_name):
                raise ModuleNotFoundError(
                    f"standalone builder kit at {root} is missing {module_name}",
                    name=module_name,
                )
            root_str = str(root)
            if not sys.path or sys.path[0] != root_str:
                sys.path.insert(0, root_str)
            module = importlib.import_module(module_name)
            origin = getattr(module, "__file__", None)
            if origin is None or not Path(origin).resolve().is_relative_to(root):
                raise ImportError(
                    f"standalone builder kit expected {module_name} inside {root}, got {origin!r}",
                    name=module_name,
                )
            return module
        return importlib.import_module(module_name)


def write_standalone_marker(scripts_dir: Path) -> Path:
    """Write the explicit packaged-kit layout marker into a standalone builder directory."""
    marker = scripts_dir / STANDALONE_MARKER
    marker.write_text(json.dumps(STANDALONE_LAYOUT, indent=2) + "\n", encoding="utf-8")
    return marker


def resolve_builder_layout(script_dir: Path) -> BuilderLayout:
    """Configure sys.path and return the builder layout for script_dir.

    Packaged kits carry an explicit standalone-kit.json marker and resolve all
    imports and policy inputs strictly inside script_dir. Source checkouts omit
    the marker and resolve shared scripts from script_dir.parent.
    """
    resolved_dir = script_dir.resolve()
    marker = resolved_dir / STANDALONE_MARKER
    if marker.is_file():
        data = json.loads(marker.read_text(encoding="utf-8"))
        if data != STANDALONE_LAYOUT:
            raise ValueError(f"invalid standalone kit marker: {marker}")
        dir_str = str(resolved_dir)
        if not sys.path or sys.path[0] != dir_str:
            sys.path.insert(0, dir_str)
        return BuilderLayout(script_dir=resolved_dir, standalone=True, policy_dir=resolved_dir)
    if len(resolved_dir.parents) < 2:
        raise FileNotFoundError(f"missing {STANDALONE_MARKER} in {resolved_dir}")
    for path in (str(resolved_dir.parent), str(resolved_dir)):
        if path not in sys.path:
            sys.path.insert(0, path)
    return BuilderLayout(
        script_dir=resolved_dir,
        standalone=False,
        policy_dir=resolved_dir.parents[1] / "lycaon/internal/pythonruntime",
    )


BUILDER_LAYOUT = resolve_builder_layout(Path(__file__).resolve().parent)
_license_policy = BUILDER_LAYOUT.load_module("license_policy")
GuestLicense = _license_policy.GuestLicense
guest_license = _license_policy.guest_license


def install_bundled_fonts(
    lock: dict[str, Any],
    cache_dir: Path,
    packages_dir: Path,
    download_verified: Callable[[str, Path, str], Path],
    sha256_file: Callable[[Path], str],
) -> list[dict[str, Any]]:
    """Extract verified redistributable Unicode TrueType fonts and license notices."""
    bundles = lock.get("bundled_fonts") or []
    if not bundles:
        return []
    fonts_dir = packages_dir / "fonts"
    fonts_dir.mkdir(parents=True, exist_ok=True)
    manifest_fonts: list[dict[str, Any]] = []
    for bundle in bundles:
        archive = download_verified(
            bundle["source_url"],
            cache_dir / "fonts" / bundle["filename"],
            bundle["source_sha256"],
        )
        license_member = bundle["license_member"]
        license_dest_name = bundle["license_dest"]
        wanted = {f["archive_member"]: f for f in bundle["files"]}
        found_files: dict[str, bytes] = {}
        license_bytes: bytes | None = None
        mode = "r:bz2" if archive.name.endswith(".bz2") else "r:gz"
        with tarfile.open(archive, mode) as tf:
            for member in tf.getmembers():
                if not member.isfile():
                    continue
                if member.name == license_member:
                    fh = tf.extractfile(member)
                    assert fh is not None
                    license_bytes = fh.read()
                elif member.name in wanted:
                    fh = tf.extractfile(member)
                    assert fh is not None
                    found_files[member.name] = fh.read()
        if license_bytes is None:
            raise RuntimeError(f"Font archive {archive.name} missing license {license_member}")
        lic_out = fonts_dir / license_dest_name
        lic_out.write_bytes(license_bytes)
        for member_name, spec in wanted.items():
            if member_name not in found_files:
                raise RuntimeError(f"Font archive {archive.name} missing {member_name}")
            out_path = fonts_dir / spec["dest_name"]
            out_path.write_bytes(found_files[member_name])
            manifest_fonts.append(
                {
                    "family": spec["family"],
                    "style": spec["style"],
                    "image_path": f"packages/fonts/{spec['dest_name']}",
                    "guest_path": f"/packages/fonts/{spec['dest_name']}",
                    "sha256": sha256_file(out_path),
                    "license": bundle["license"],
                    "license_path": f"packages/fonts/{license_dest_name}",
                    "source_url": bundle["source_url"],
                }
            )
            print(f"[font] {spec['family']} {spec['style']} -> /packages/fonts/{spec['dest_name']}")
    return manifest_fonts


_BUILTIN_NOTICE_SPECS: tuple[tuple[str, str], ...] = (
    ("zlib", "- zlib {version} (Zlib License) — built into WASI guest for PNG/DEFLATE support"),
    ("bzip2", "- bzip2 {version} (bzip2-1.0.6 License) — built into WASI guest for bz2 compression"),
    ("sqlite3", "- SQLite3 {version} (Public Domain) — built into WASI guest for sqlite3 stdlib"),
    ("libjpeg", "- libjpeg (IJG) {version} (IJG License) — built into WASI guest for Pillow JPEG codec"),
    ("pillow", "- Pillow {version} built-in PIL._imaging C extension (MIT-CMU)"),
    ("lxml", "- lxml {version} built-in lxml.etree & lxml._elementpath Cython/C extensions (BSD-3-Clause)"),
    ("regex", "- regex {version} built-in regex._regex C extension (Apache-2.0)"),
    ("numpy", "- NumPy {version} built-in WASI C/C++ extensions with lapack_lite backend (BSD-3-Clause)"),
    ("pandas", "- pandas {version} built-in WASI Cython/C/C++ extensions (BSD-3-Clause)"),
)
_XML_BUILTIN_KEYS = ("libxml2", "libxslt")
_REQUIRED_BUILTIN_KEYS = frozenset(k for k, _ in _BUILTIN_NOTICE_SPECS) | frozenset(_XML_BUILTIN_KEYS)


def _default_interpreter_metadata() -> dict[str, Any]:
    lock_path = BUILDER_LAYOUT.script_dir / "lock.json"
    if not lock_path.is_file():
        raise ValueError(f"missing interpreter metadata and lock file: {lock_path}")
    lock = json.loads(lock_path.read_text(encoding="utf-8"))
    interp = lock.get("interpreter")
    if not isinstance(interp, dict):
        raise ValueError(f"lock file {lock_path} is missing interpreter metadata")
    return interp


def _require_nonempty_str(mapping: dict[str, Any], key: str, label: str) -> str:
    val = mapping.get(key)
    if not isinstance(val, str) or not val.strip():
        raise ValueError(f"{label} missing non-empty string field {key!r}")
    return val.strip()


def _validate_notice_sources(
    manifest_dists: list[dict[str, Any]],
    locked: Any,
    builtins: dict[str, str],
) -> None:
    seen_manifest: set[str] = set()
    manifest_by_name: dict[str, dict[str, Any]] = {}
    for dist in manifest_dists:
        norm = _require_nonempty_str(dist, "normalized_name", "manifest distribution")
        ver = _require_nonempty_str(dist, "version", f"manifest distribution {norm}")
        if norm in seen_manifest:
            raise ValueError(f"duplicate manifest distribution: {norm}")
        seen_manifest.add(norm)
        manifest_by_name[norm] = dist
        if norm in builtins and ver != builtins[norm]:
            raise ValueError(
                f"manifest distribution {norm} version {ver!r} differs from interpreter builtin {builtins[norm]!r}"
            )
    if locked:
        locked_by_name: dict[str, dict[str, Any]] = {}
        for entry in locked:
            norm = _require_nonempty_str(entry, "normalized_name", "locked distribution")
            _require_nonempty_str(entry, "version", f"locked distribution {norm}")
            if norm in locked_by_name:
                raise ValueError(f"duplicate locked distribution: {norm}")
            locked_by_name[norm] = entry
        for norm, dist in manifest_by_name.items():
            if norm not in locked_by_name:
                raise ValueError(f"manifest distribution missing from lock: {norm}")
            locked_ver = locked_by_name[norm]["version"].strip()
            if dist["version"].strip() != locked_ver:
                raise ValueError(
                    f"manifest distribution {norm} version {dist['version']!r} differs from lock version {locked_ver!r}"
                )


def write_third_party_notices(
    image_dir: Path,
    manifest_dists: list[dict[str, Any]],
    bundled_fonts: list[dict[str, Any]],
    locked=(),
    interpreter: dict[str, Any] | None = None,
) -> str:
    """Write THIRD_PARTY_NOTICES.txt listing all bundled distributions, fonts, and native libs."""
    interp = _default_interpreter_metadata() if interpreter is None else interpreter
    if not isinstance(interp, dict):
        raise ValueError("interpreter metadata must be a mapping")
    py_ver = _require_nonempty_str(interp, "version", "interpreter")
    wasi_sdk = _require_nonempty_str(interp, "wasi_sdk", "interpreter")
    raw_builtins = interp.get("builtin_extensions")
    if not isinstance(raw_builtins, dict):
        raise ValueError("interpreter metadata missing builtin_extensions mapping")
    builtins: dict[str, str] = {}
    for key in sorted(_REQUIRED_BUILTIN_KEYS):
        builtins[key] = _require_nonempty_str(raw_builtins, key, "interpreter.builtin_extensions")
    _validate_notice_sources(manifest_dists, locked, builtins)

    lines = [
        "Painted Wolf Portable Python — Third-Party Notices",
        "==================================================",
        "",
        "Interpreter & Built-in WASI Native Components:",
        f"- CPython {py_ver} (PSF-2.0)",
        f"- WASI-SDK {wasi_sdk} / wasi-libc (Apache-2.0 WITH LLVM-exception / MIT)",
    ]
    for key, template in _BUILTIN_NOTICE_SPECS[:4]:
        lines.append(template.format(version=builtins[key]))
    lines.append(
        f"- libxml2 {builtins['libxml2']} & libxslt {builtins['libxslt']} (MIT) — "
        "built into WASI guest for lxml.etree XPath/XML support"
    )
    for key, template in _BUILTIN_NOTICE_SPECS[4:]:
        lines.append(template.format(version=builtins[key]))
    lines.extend([
        "",
        "Bundled Python Distributions:",
    ])
    for d in sorted(manifest_dists, key=lambda x: x["normalized_name"]):
        vis = "public" if d["public"] else "dependency"
        lines.append(f"- {d['name']} {d['version']} ({d['license']}) [{vis}] — {d['source_url']}")
    if bundled_fonts:
        lines.append("")
        lines.append("Bundled Redistributable Fonts:")
        for f in bundled_fonts:
            lines.append(
                f"- {f['family']} {f['style']} ({f['license']}) at {f['guest_path']} "
                f"(license text: {f['license_path']}) — {f['source_url']}"
            )
    reportlab_dist = next(
        (d for d in manifest_dists if d.get("normalized_name") == "reportlab"),
        None,
    )
    if reportlab_dist is not None:
        dist_info = reportlab_dist.get("dist_info_path", f"packages/reportlab-{reportlab_dist['version']}.dist-info")
        lines.extend([
            "",
            "ReportLab License & Bundled Wheel Font Attributions:",
            f"- ReportLab {reportlab_dist['version']} BSD license: {dist_info}/licenses/LICENSE",
            "- Bitstream Vera fonts license: packages/reportlab/fonts/bitstream-vera-license.txt",
            "- DarkGarden font licenses, attribution, and source: packages/reportlab/fonts/DarkGarden-copying.txt, "
            "packages/reportlab/fonts/DarkGarden-copying-gpl.txt, packages/reportlab/fonts/DarkGarden-readme.txt, "
            "packages/reportlab/fonts/DarkGarden-changelog.txt, packages/reportlab/fonts/DarkGarden.sfd",
            "- ReportLab font directory overview: packages/reportlab/fonts/00readme.txt",
        ])
    lgpl_dists = [
        d for d in sorted(manifest_dists, key=lambda x: x["normalized_name"])
        if guest_license(d, locked) == GuestLicense.LGPL_SOURCE
    ]
    if lgpl_dists:
        lines.extend([
            "",
            "LGPL-3.0 Guest-Library Distribution & Source Availability:",
            "  The Portable Python WASI guest image is distributed separately from host",
            "  sidecar binaries (e.g. Git, OpenGrep). The following guest Python libraries",
            "  are licensed under the GNU Lesser General Public License v3:",
        ])
        for d in lgpl_dists:
            lines.append(f"  - {d['name']} {d['version']} ({d['license']}) — {d['source_url']}")
        lines.extend([
            "  Complete corresponding source archives, license texts, copyright notices,",
            "  local patches (including the fpdf2 WASI URL-loader refusal patch), build",
            "  scripts, and recipient relink/rebuild instructions are provided with the",
            "  release artifacts and in scripts/portable-python/LGPL_COMPLIANCE.md.",
        ])
    lines.append("")
    out = image_dir / "THIRD_PARTY_NOTICES.txt"
    out.write_text("\n".join(lines), encoding="utf-8")
    return "THIRD_PARTY_NOTICES.txt"


def _refresh_record_entry(
    packages_root: Path,
    dist_info_glob: str,
    rel_path: str,
    target_file: Path,
    record_hash: Callable[[Path], tuple[str, int]],
) -> None:
    h, sz = record_hash(target_file)
    for dist_info in packages_root.glob(dist_info_glob):
        rec = dist_info / "RECORD"
        if rec.is_file():
            lines = rec.read_text(encoding="utf-8").splitlines()
            updated = [
                f"{rel_path},{h},{sz}" if line.startswith(f"{rel_path},") else line
                for line in lines
            ]
            rec.write_text("\n".join(updated) + "\n", encoding="utf-8")


def apply_wasi_package_patches(
    packages_root: Path,
    record_hash: Callable[[Path], tuple[str, int]],
) -> list[dict[str, str]]:
    """Apply minimal, auditable WASI compatibility patches and refresh RECORD."""
    patches: list[dict[str, str]] = []

    # Patch 1: pytest's _pytest/compat.py checks win32/emscripten for os.getuid()
    # but omits wasi, breaking the tmp_path fixture on wasm32-wasi.
    compat_py = packages_root / "_pytest" / "compat.py"
    if compat_py.is_file():
        old = 'if sys.platform == "win32" or sys.platform == "emscripten":'
        new = 'if sys.platform in ("win32", "emscripten", "wasi"):'
        text = compat_py.read_text(encoding="utf-8")
        if old in text:
            compat_py.write_text(text.replace(old, new, 1), encoding="utf-8")
            _refresh_record_entry(packages_root, "pytest-*.dist-info", "_pytest/compat.py", compat_py, record_hash)
            patches.append(
                {
                    "target": "packages/_pytest/compat.py",
                    "reason": "Treat sys.platform == 'wasi' like emscripten/win32 in get_user_id() so tmp_path fixture works without os.getuid()",
                }
            )

    # Patch 2: sympy 1.14.0 sympy/external/gmpy.py imports ctypes.c_long/sizeof
    # solely to compute LONG_MAX, but wasm32-wasi CPython omits _ctypes/libffi.
    gmpy_py = packages_root / "sympy" / "external" / "gmpy.py"
    if gmpy_py.is_file():
        old_imp = "from ctypes import c_long, sizeof"
        old_max = "LONG_MAX = (1 << (8*sizeof(c_long) - 1)) - 1"
        text = gmpy_py.read_text(encoding="utf-8")
        if old_imp in text and old_max in text:
            updated_text = text.replace(old_imp, "import struct as _struct", 1).replace(
                old_max, "LONG_MAX = (1 << (8*_struct.calcsize('l') - 1)) - 1", 1
            )
            gmpy_py.write_text(updated_text, encoding="utf-8")
            _refresh_record_entry(packages_root, "sympy-*.dist-info", "sympy/external/gmpy.py", gmpy_py, record_hash)
            patches.append(
                {
                    "target": "packages/sympy/external/gmpy.py",
                    "reason": "Compute LONG_MAX via stdlib struct.calcsize('l') instead of ctypes.sizeof(c_long) so SymPy imports cleanly on wasm32-wasi without _ctypes",
                }
            )

    # Patch 3: fpdf2 2.9.0 fpdf/image_parsing.py unconditionally imports
    # urllib.request.HTTPSHandler and subclasses http.client.HTTPSConnection,
    # which CPython omits on wasm32-wasi (no _ssl). Instead of falling back to
    # plain HTTP classes, replace missing HTTPS classes with fail-closed
    # refusing stubs and explicitly refuse all remote URL image fetches so
    # local file/BytesIO/PIL image loading works with zero unmediated network
    # activity or HTTP downgrade.
    img_parsing_py = packages_root / "fpdf" / "image_parsing.py"
    if img_parsing_py.is_file():
        old_import_block = (
            "from urllib.request import (\n"
            "    HTTPHandler,\n"
            "    HTTPRedirectHandler,\n"
            "    HTTPSHandler,\n"
            "    ProxyHandler,\n"
            "    Request,\n"
            "    build_opener,\n"
            ")"
        )
        new_import_block = (
            "from urllib.request import (\n"
            "    BaseHandler as _PWBaseHandler,\n"
            "    HTTPHandler,\n"
            "    HTTPRedirectHandler,\n"
            "    ProxyHandler,\n"
            "    Request,\n"
            "    build_opener,\n"
            ")\n"
            "_PW_FPDF_URL_DISABLED_MSG = (\n"
            '    "fpdf2 URL image loading is disabled in Portable Python; "\n'
            '    "pass a local file path, BytesIO, or PIL Image"\n'
            ")\n"
            "try:\n"
            "    from urllib.request import HTTPSHandler\n"
            "except ImportError:\n"
            "    class HTTPSHandler(_PWBaseHandler):\n"
            "        def https_open(self, req):\n"
            "            raise FPDFResourceAccessError(_PW_FPDF_URL_DISABLED_MSG)\n"
            "_PW_HTTPS_CONNECTION_BASE = getattr(http.client, \"HTTPSConnection\", None)\n"
            "if _PW_HTTPS_CONNECTION_BASE is None:\n"
            "    class _PW_HTTPS_CONNECTION_BASE:\n"
            "        def __init__(self, *args, **kwargs):\n"
            "            raise FPDFResourceAccessError(_PW_FPDF_URL_DISABLED_MSG)"
        )
        old_validate = (
            "def _validate_remote_url_access(\n"
            "    url: str,\n"
            "    resource_access_policy: ResourceAccessPolicy,\n"
            ") -> tuple[ipaddress.IPv4Address | ipaddress.IPv6Address, ...]:\n"
            "    parsed_url = urlsplit(url)"
        )
        new_validate = (
            "def _validate_remote_url_access(\n"
            "    url: str,\n"
            "    resource_access_policy: ResourceAccessPolicy,\n"
            ") -> tuple[ipaddress.IPv4Address | ipaddress.IPv6Address, ...]:\n"
            "    raise FPDFResourceAccessError(f\"{_PW_FPDF_URL_DISABLED_MSG}: {url!r}\")\n"
            "    parsed_url = urlsplit(url)"
        )
        old_opener = (
            "def _build_remote_resource_opener(\n"
            "    resource_access_policy: ResourceAccessPolicy,\n"
            "    pinned_addresses_by_url: dict[\n"
            "        str, tuple[ipaddress.IPv4Address | ipaddress.IPv6Address, ...]\n"
            "    ],\n"
            ") -> Any:\n"
            "    return build_opener("
        )
        new_opener = (
            "def _build_remote_resource_opener(\n"
            "    resource_access_policy: ResourceAccessPolicy,\n"
            "    pinned_addresses_by_url: dict[\n"
            "        str, tuple[ipaddress.IPv4Address | ipaddress.IPv6Address, ...]\n"
            "    ],\n"
            ") -> Any:\n"
            "    raise FPDFResourceAccessError(_PW_FPDF_URL_DISABLED_MSG)\n"
            "    return build_opener("
        )
        text = img_parsing_py.read_text(encoding="utf-8")
        if old_import_block in text and old_validate in text and old_opener in text:
            patched_text = (
                text.replace(old_import_block, new_import_block, 1)
                .replace("http.client.HTTPSConnection", "_PW_HTTPS_CONNECTION_BASE")
                .replace(old_validate, new_validate, 1)
                .replace(old_opener, new_opener, 1)
            )
            img_parsing_py.write_text(patched_text, encoding="utf-8")
            _refresh_record_entry(packages_root, "fpdf2-*.dist-info", "fpdf/image_parsing.py", img_parsing_py, record_hash)
            patches.append(
                {
                    "target": "packages/fpdf/image_parsing.py",
                    "reason": "Replace absent WASI HTTPS classes with fail-closed refusing stubs and explicitly refuse all remote URL image fetches without falling back to plain HTTP",
                }
            )

    # Patch 4: PyJWT 2.15.1 jwt/jwks_client.py unconditionally imports
    # ssl.SSLContext at module import time, breaking offline `import jwt`
    # on wasm32-wasi (no _ssl). Guard SSLContext and fail closed in fetch_data
    # if HTTPSHandler is unavailable (no plain-HTTP downgrade).
    jwks_py = packages_root / "jwt" / "jwks_client.py"
    if jwks_py.is_file():
        old_ssl = "from ssl import SSLContext"
        new_ssl = (
            "try:\n"
            "    from ssl import SSLContext\n"
            "except ImportError:\n"
            "    SSLContext = object  # type: ignore[misc,assignment]"
        )
        old_fetch = (
            "            handlers: list[Any] = [_NoRedirectHandler()]\n"
            "            if self.ssl_context is not None:\n"
            "                handlers.append(urllib.request.HTTPSHandler(context=self.ssl_context))"
        )
        new_fetch = (
            "            if not hasattr(urllib.request, \"HTTPSHandler\"):\n"
            "                raise PyJWKClientConnectionError(\n"
            "                    \"PyJWKClient remote HTTPS JWKS fetching is disabled in Portable Python without _ssl; \"\n"
            "                    \"use offline key verification or mediated requests\"\n"
            "                )\n"
            "            handlers: list[Any] = [_NoRedirectHandler()]\n"
            "            if self.ssl_context is not None:\n"
            "                handlers.append(urllib.request.HTTPSHandler(context=self.ssl_context))"
        )
        text = jwks_py.read_text(encoding="utf-8")
        if old_ssl in text and old_fetch in text:
            patched_text = text.replace(old_ssl, new_ssl, 1).replace(old_fetch, new_fetch, 1)
            jwks_py.write_text(patched_text, encoding="utf-8")
            _refresh_record_entry(packages_root, "pyjwt-*.dist-info", "jwt/jwks_client.py", jwks_py, record_hash)
            patches.append(
                {
                    "target": "packages/jwt/jwks_client.py",
                    "reason": "Guard absent WASI ssl.SSLContext so offline import jwt succeeds and fail closed in PyJWKClient.fetch_data without plain-HTTP downgrade",
                }
            )

    # Patch 5: xlrd 2.0.2 xlrd/book.py unconditionally imports mmap, which
    # CPython omits on wasm32-wasi. Fall back to standard file reads (use_mmap=False).
    xlrd_book_py = packages_root / "xlrd" / "book.py"
    if xlrd_book_py.is_file():
        old_mmap = "\nimport mmap\n"
        new_mmap = "\ntry:\n    import mmap\nexcept ImportError:\n    mmap = None\n"
        old_use = "        self.use_mmap = use_mmap\n"
        new_use = "        self.use_mmap = bool(use_mmap and mmap is not None)\n"
        text = xlrd_book_py.read_text(encoding="utf-8")
        if old_mmap in text and old_use in text:
            patched_text = text.replace(old_mmap, new_mmap, 1).replace(old_use, new_use, 1)
            xlrd_book_py.write_text(patched_text, encoding="utf-8")
            _refresh_record_entry(packages_root, "xlrd-*.dist-info", "xlrd/book.py", xlrd_book_py, record_hash)
            patches.append(
                {
                    "target": "packages/xlrd/book.py",
                    "reason": "Guard absent WASI mmap module and disable use_mmap when mmap is unavailable so legacy .xls files read via standard file I/O",
                }
            )

    # Patch 6: icalendar 7.3.2 triggers a 22-level nested import chain
    # (icalendar -> ... -> dateutil.tz -> importlib.resources -> tempfile ->
    # shutil -> bz2 -> _compression) that exceeds wasm2c's call-stack depth
    # limit (WASM_RT_TRAP_EXHAUSTION). Pre-importing dateutil.tz at top level
    # keeps peak import nesting shallow (~10) with zero semantic change.
    ical_init_py = packages_root / "icalendar" / "__init__.py"
    if ical_init_py.is_file():
        marker = "import dateutil.tz as _pw_dateutil_tz  # noqa: F401"
        text = ical_init_py.read_text(encoding="utf-8")
        if marker not in text:
            ical_init_py.write_text(marker + "\n" + text, encoding="utf-8")
            _refresh_record_entry(packages_root, "icalendar-*.dist-info", "icalendar/__init__.py", ical_init_py, record_hash)
            patches.append(
                {
                    "target": "packages/icalendar/__init__.py",
                    "reason": "Pre-import dateutil.tz at shallow module depth so icalendar's transitive import chain stays well below wasm2c's call-stack depth limit",
                }
            )

    # Patch 7: pandas 2.2.3 imports optional stdlib ctypes (Windows WinError / interchange)
    # and mmap (memory_map=True) which CPython omits on wasm32-wasi. Guard cleanly.
    ctypes_guard = (
        "\ntry:\n"
        "    import ctypes\n"
        "except ImportError:\n"
        "    ctypes = None  # type: ignore[assignment]\n"
    )
    for rel in ("pandas/errors/__init__.py", "pandas/core/interchange/from_dataframe.py"):
        target = packages_root / rel
        if target.is_file():
            text = target.read_text(encoding="utf-8")
            if "\nimport ctypes\n" in text:
                target.write_text(text.replace("\nimport ctypes\n", ctypes_guard, 1), encoding="utf-8")
                _refresh_record_entry(packages_root, "pandas-*.dist-info", rel, target, record_hash)
                patches.append(
                    {
                        "target": f"packages/{rel}",
                        "reason": "Guard optional ctypes import on wasm32-wasi where CPython omits _ctypes/libffi",
                    }
                )
    mmap_guard = (
        "\ntry:\n"
        "    import mmap\n"
        "except ImportError:\n"
        "    class _PWNoMmap:\n"
        "        class mmap:\n"
        "            pass\n"
        "    mmap = _PWNoMmap  # type: ignore[assignment]\n"
    )
    for rel in ("pandas/io/common.py", "pandas/io/excel/_openpyxl.py"):
        target = packages_root / rel
        if target.is_file():
            text = target.read_text(encoding="utf-8")
            if "\nimport mmap\n" in text:
                target.write_text(text.replace("\nimport mmap\n", mmap_guard, 1), encoding="utf-8")
                _refresh_record_entry(packages_root, "pandas-*.dist-info", rel, target, record_hash)
                patches.append(
                    {
                        "target": f"packages/{rel}",
                        "reason": "Guard optional mmap import on wasm32-wasi where CPython omits mmap",
                    }
                )
    return patches
