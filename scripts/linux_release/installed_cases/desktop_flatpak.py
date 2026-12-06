"""Real installed-product driver for external-files/flatpak-file-forwarding."""
from __future__ import annotations

import os
from pathlib import Path
import re
import secrets
import shlex
import shutil
import subprocess
import tempfile

from .app import InstalledApp, session_environment
from .desktop_ui import interactive_window
from .records import CaseFailed, CaseUnavailable, retain

_DOC_ID_RE = re.compile(r"^[A-Za-z0-9._-]+$")
_APP_ID_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z_][A-Za-z0-9_-]*){2,}$")
_PORTAL_UNAVAILABLE_TOKENS = (
    "org.freedesktop.portal.documents",
    "document portal",
    "cannot autolaunch d-bus",
    "failed to connect to bus",
    "no such service",
    "connection refused",
    "fusermount",
    "fuse",
)


def _default_application_dirs() -> list[Path]:
    xdg_data_home = Path(os.environ.get("XDG_DATA_HOME") or (Path.home() / ".local/share"))
    return [
        xdg_data_home / "applications",
        Path.home() / ".local/share/flatpak/exports/share/applications",
        Path("/var/lib/flatpak/exports/share/applications"),
        Path("/usr/local/share/applications"),
        Path("/usr/share/applications"),
    ]


def _parse_flatpak_exec(exec_line: str) -> dict | None:
    try:
        tokens = shlex.split(exec_line)
    except ValueError:
        return None
    if len(tokens) < 3 or Path(tokens[0]).name != "flatpak" or tokens[1] != "run":
        return None
    has_file_forwarding = (
        "--file-forwarding" in tokens
        or "@@" in tokens
        or "@@u" in tokens
    )
    if not has_file_forwarding:
        return None
    app_id = None
    skip_next = False
    for token in tokens[2:]:
        if skip_next:
            skip_next = False
            continue
        if token in {"--branch", "--arch", "--command", "--cwd"}:
            skip_next = True
            continue
        if token.startswith("-"):
            continue
        if _APP_ID_RE.match(token):
            app_id = token
            break
    if not app_id:
        return None
    return {
        "app_id": app_id,
        "exec": exec_line,
        "has_file_forwarding_flag": "--file-forwarding" in tokens,
        "has_at_markers": ("@@" in tokens or "@@u" in tokens),
    }


def _find_flatpak_editor_entries(app_dirs: list[Path] | None = None) -> list[dict]:
    found: list[dict] = []
    seen_apps: set[str] = set()
    for directory in app_dirs if app_dirs is not None else _default_application_dirs():
        if not directory.is_dir():
            continue
        try:
            entries = sorted(directory.glob("*.desktop"))
        except OSError:
            continue
        for desktop_file in entries:
            try:
                text = desktop_file.read_text(encoding="utf-8", errors="replace")
            except OSError:
                continue
            in_main_section = False
            for raw_line in text.splitlines():
                line = raw_line.strip()
                if not line or line.startswith("#"):
                    continue
                if line.startswith("["):
                    in_main_section = line == "[Desktop Entry]"
                    continue
                if in_main_section and line.startswith("Exec="):
                    parsed = _parse_flatpak_exec(line[len("Exec=") :].strip())
                    if parsed and parsed["app_id"] not in seen_apps:
                        seen_apps.add(parsed["app_id"])
                        found.append({"desktop_file": str(desktop_file), **parsed})
                    break
    return found


def _validate_exported_path(raw_stdout: bytes, original: Path, uid: int) -> tuple[Path, str]:
    decoded = raw_stdout.decode("utf-8", errors="strict")
    lines = [line for line in decoded.splitlines() if line]
    if len(lines) != 1:
        raise CaseFailed(f"flatpak document-export returned {len(lines)} lines, expected 1")
    exported = Path(lines[0])
    if not exported.is_absolute():
        raise CaseFailed(f"flatpak document-export returned non-absolute path: {lines[0]!r}")
    if ".." in exported.parts:
        raise CaseFailed(f"flatpak document-export path contains traversal segment: {lines[0]!r}")
    expected_prefix = Path(f"/run/user/{uid}/doc")
    try:
        rel = exported.relative_to(expected_prefix)
    except ValueError:
        raise CaseFailed(
            f"flatpak document-export path {lines[0]!r} is outside {str(expected_prefix)!r}"
        ) from None
    if len(rel.parts) != 2:
        raise CaseFailed(
            f"flatpak document-export path {lines[0]!r} must have <doc-id>/<basename> shape"
        )
    doc_id, basename = rel.parts
    if doc_id in {".", ".."} or not _DOC_ID_RE.match(doc_id):
        raise CaseFailed(f"flatpak document-export returned invalid doc_id: {doc_id!r}")
    if basename != original.name:
        raise CaseFailed(
            f"flatpak document-export basename {basename!r} != original {original.name!r}"
        )
    return exported, doc_id


def _export_and_verify_portal_document(
    flatpak_bin: str,
    app_id: str,
    probe_file: Path,
    expected_marker: str,
    env: dict[str, str],
    uid: int,
) -> dict:
    export_cmd = [
        flatpak_bin,
        "document-export",
        "--unique",
        "--transient",
        "--allow-read",
        "--allow-write",
        f"--app={app_id}",
        "--",
        str(probe_file),
    ]
    try:
        export_res = subprocess.run(
            export_cmd,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=10,
            check=False,
        )
    except subprocess.TimeoutExpired:
        raise CaseUnavailable("flatpak-document-export-timed-out") from None

    if export_res.returncode != 0:
        stderr_text = export_res.stderr.decode("utf-8", errors="replace").strip()
        lower = stderr_text.lower()
        if any(token in lower for token in _PORTAL_UNAVAILABLE_TOKENS):
            raise CaseUnavailable(
                f"flatpak-document-portal-unavailable: rc={export_res.returncode} stderr={stderr_text[:200]!r}"
            )
        raise CaseFailed(
            f"flatpak document-export failed: rc={export_res.returncode} stderr={stderr_text[:200]!r}"
        )

    exported, doc_id = _validate_exported_path(export_res.stdout, probe_file, uid)
    unexport_rc: int | None = None
    try:
        try:
            content = exported.read_text(encoding="utf-8")
        except OSError as error:
            raise CaseFailed(f"exported flatpak document path is unreadable: {error}") from None
        if expected_marker not in content:
            raise CaseFailed("exported flatpak document content did not match probe marker")
    finally:
        unexport_res = subprocess.run(
            [flatpak_bin, "document-unexport", "--doc-id", doc_id],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=env,
            timeout=10,
            check=False,
        )
        unexport_rc = unexport_res.returncode

    if unexport_rc != 0:
        raise CaseFailed(f"flatpak document-unexport failed for doc_id={doc_id!r}: rc={unexport_rc}")

    return {
        "app_id": app_id,
        "doc_id": doc_id,
        "exported_path": str(exported),
        "content_verified": True,
        "unexport_rc": unexport_rc,
    }


def execute_flatpak_file_forwarding(binding: dict, root: Path) -> dict:
    """Exercise Flatpak document-portal forwarding alongside the real installed app.

    Per Decisions 080/081/083:
    - Returns 'unverified' if flatpak, a Flatpak editor .desktop entry, or the
      document portal is unavailable on the guest.
    - Launches the real InstalledApp, verifies /health == 200, and validates a real
      flatpak document-export -> read -> document-unexport round-trip (failing closed
      with CaseFailed on any broken app or broken portal contract).
    - Honestly returns 'unverified' (never 'passed') until triggering open_external
      inside the running installed GUI and observing the Flatpak editor receive the
      forwarded document path is wired end-to-end.
    """
    flatpak_bin = shutil.which("flatpak")
    if not flatpak_bin:
        return retain(
            binding,
            "external-files",
            "flatpak-file-forwarding",
            root,
            "unverified",
            {"reason": "flatpak-binary-unavailable", "flatpak_present": False},
        )

    editor_entries = _find_flatpak_editor_entries()
    if not editor_entries:
        return retain(
            binding,
            "external-files",
            "flatpak-file-forwarding",
            root,
            "unverified",
            {
                "reason": "flatpak-editor-desktop-entry-unavailable",
                "flatpak_present": True,
                "flatpak_editors_found": 0,
            },
        )

    selected_editor = editor_entries[0]
    marker = f"pw-flatpak-marker-{secrets.token_hex(8)}"
    observations: dict = {
        "flatpak_bin": flatpak_bin,
        "selected_editor": selected_editor,
        "sub_assertions": {
            "installed_app_launch_and_health": "not_run",
            "flatpak_editor_desktop_entry": "passed",
            "flatpak_document_portal_roundtrip": "not_run",
            "installed_app_open_in_flatpak_editor_ui": "unverified",
        },
    }
    app = InstalledApp(binding)
    status = "failed"
    try:
        with app:
            observations["interactive_window"] = interactive_window(app)
            health = app.request("GET", "/health")
            observations["engine_health"] = health["status"]
            if health["status"] != 200:
                observations["sub_assertions"]["installed_app_launch_and_health"] = "failed"
                raise CaseFailed(f"installed app engine /health returned {health['status']}")
            observations["sub_assertions"]["installed_app_launch_and_health"] = "passed"

            env = dict(os.environ)
            env.update(session_environment(app.observations.get("session", {})))
            env["LC_ALL"] = "C"

            with tempfile.TemporaryDirectory(prefix="pw-flatpak-probe-") as tmpdir:
                probe_file = Path(tmpdir) / "notes-flatpak.txt"
                probe_file.write_text(f"{marker}\n", encoding="utf-8")
                observations["portal_roundtrip"] = _export_and_verify_portal_document(
                    flatpak_bin,
                    selected_editor["app_id"],
                    probe_file,
                    marker,
                    env,
                    os.getuid(),
                )
            observations["sub_assertions"]["flatpak_document_portal_roundtrip"] = "passed"

        observations["reason"] = "flatpak-editor-launch-from-installed-app-unverified-after-portal-roundtrip-passed"
        observations["sub_assertions"]["installed_app_open_in_flatpak_editor_ui"] = (
            "unverified: installed-app-flatpak-editor-launch-observation-not-yet-wired"
        )
        status = "unverified"
    except CaseUnavailable as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "failed"
    finally:
        app.stop()
        observations["desktop"] = app.observations

    if status != "failed" and (
        not app.observations.get("capture_complete") or app.observations.get("output_limit")
    ):
        status = "failed"
        observations["reason"] = "installed-app-capture-incomplete-or-output-limit"

    return retain(
        binding,
        "external-files",
        "flatpak-file-forwarding",
        root,
        status,
        observations,
        app.streams(),
    )
