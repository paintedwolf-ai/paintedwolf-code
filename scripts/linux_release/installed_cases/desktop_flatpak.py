"""Real installed-product driver for external-files/flatpak-file-forwarding."""
from __future__ import annotations

import os
from pathlib import Path
import re
import secrets
import shutil
import subprocess
import tempfile
import time

from .app import InstalledApp, session_environment
from .desktop_ui import interactive_window
from .flatpak.catalog import _find_flatpak_editor_entries, _select_flatpak_editor
from .flatpak.editor import (
    _inspect_flatpak_editor_atspi, _select_external_editor_via_ui, _trigger_open_fixture_in_editor_via_ui,
)
from .records import CaseFailed, CaseUnavailable, retain

_DOC_ID_RE = re.compile(r"^[A-Za-z0-9._-]+$")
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


def _unexport_portal_document(flatpak_bin: str, doc_id: str, env: dict[str, str]) -> int:
    try:
        unexport_res = subprocess.run(
            [flatpak_bin, "document-unexport", "--doc-id", doc_id],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=env,
            timeout=10,
            check=False,
        )
    except subprocess.TimeoutExpired as error:
        raise CaseFailed(f"flatpak document-unexport timed out for doc_id={doc_id!r}") from error
    return unexport_res.returncode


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
        unexport_rc = _unexport_portal_document(flatpak_bin, doc_id, env)

    if unexport_rc != 0:
        raise CaseFailed(f"flatpak document-unexport failed for doc_id={doc_id!r}: rc={unexport_rc}")

    return {
        "app_id": app_id,
        "doc_id": doc_id,
        "exported_path": str(exported),
        "content_verified": True,
        "unexport_rc": unexport_rc,
    }


def _list_portal_documents(flatpak_bin: str, app_id: str, env: dict[str, str]) -> dict[str, str]:
    """Return {doc_id: origin_path} currently exported to app_id via xdg-document-portal."""
    try:
        res = subprocess.run(
            [flatpak_bin, "documents", "--columns=id,origin", app_id],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=10,
            check=False,
        )
    except subprocess.TimeoutExpired:
        raise CaseUnavailable("flatpak-documents-timed-out") from None
    if res.returncode != 0:
        stderr_text = res.stderr.decode("utf-8", errors="replace").strip()
        lower = stderr_text.lower()
        if any(token in lower for token in _PORTAL_UNAVAILABLE_TOKENS):
            raise CaseUnavailable(
                f"flatpak-document-portal-unavailable: rc={res.returncode} stderr={stderr_text[:200]!r}"
            )
        raise CaseFailed(f"flatpak documents failed: rc={res.returncode} stderr={stderr_text[:200]!r}")
    docs: dict[str, str] = {}
    for raw_line in res.stdout.decode("utf-8", errors="replace").splitlines():
        line = raw_line.strip()
        if not line:
            continue
        parts = line.split("\t")
        if len(parts) < 2:
            parts = line.split(None, 1)
        if len(parts) >= 2:
            doc_id = parts[0].strip()
            origin = parts[1].strip()
            if _DOC_ID_RE.match(doc_id) and origin.startswith("/"):
                docs[doc_id] = origin
    return docs


def _list_flatpak_instances(flatpak_bin: str, app_id: str, env: dict[str, str]) -> list[dict]:
    """Return running confined Flatpak instances matching app_id from `flatpak ps`."""
    try:
        res = subprocess.run(
            [flatpak_bin, "ps", "--columns=instance,pid,child-pid,application"],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=10,
            check=False,
        )
    except subprocess.TimeoutExpired as error:
        raise CaseUnavailable("Flatpak instance inventory timed out") from error
    if res.returncode != 0:
        raise CaseUnavailable("Flatpak instance inventory unavailable")
    instances: list[dict] = []
    for raw_line in res.stdout.decode("utf-8", errors="replace").splitlines():
        line = raw_line.strip()
        if not line:
            continue
        parts = [part.strip() for part in line.split("\t")]
        if len(parts) < 4:
            parts = line.split()
        if len(parts) < 4:
            continue
        instance_id, pid_raw, child_pid_raw, app_col = parts[0], parts[1], parts[2], parts[3]
        if app_col != app_id:
            continue
        try:
            pid = int(pid_raw)
        except ValueError:
            pid = 0
        try:
            child_pid = int(child_pid_raw)
        except ValueError:
            child_pid = 0
        instances.append({
            "instance_id": instance_id,
            "pid": pid,
            "child_pid": child_pid,
            "application": app_col,
        })
    return instances


def _kill_flatpak_instance(flatpak_bin: str, instance_id: str, env: dict[str, str]) -> int:
    try:
        res = subprocess.run(
            [flatpak_bin, "kill", instance_id],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=env,
            timeout=10,
            check=False,
        )
    except subprocess.TimeoutExpired as error:
        raise CaseFailed(f"flatpak editor shutdown timed out for instance={instance_id!r}") from error
    return res.returncode


def _exercise_installed_app_flatpak_editor_ui(
    app: InstalledApp,
    flatpak_bin: str,
    selected_editor: dict,
    env: dict[str, str],
    uid: int,
    *,
    timeout: float = 30.0,
) -> dict:
    """Open a fixture file from the installed app into the chosen Flatpak editor and verify delivery."""
    if not selected_editor.get("catalog_supported"):
        raise CaseUnavailable(f"flatpak-editor-not-in-product-catalog:{selected_editor['app_id']}")
    if selected_editor.get("shadowed_by_native_cli"):
        raise CaseUnavailable(
            f"flatpak-editor-shadowed-by-native-cli:{selected_editor.get('linux_cli', '')}"
        )

    app_id = selected_editor["app_id"]
    display_name = selected_editor["display_name"]
    ui_marker = f"pw-flatpak-ui-{secrets.token_hex(8)}"
    fixture_name = "notes-flatpak.txt"

    pre_docs = _list_portal_documents(flatpak_bin, app_id, env)
    pre_instance_ids = {row["instance_id"] for row in _list_flatpak_instances(flatpak_bin, app_id, env)}

    settings_receipt = _select_external_editor_via_ui(app, display_name)

    observed_doc_id: str | None = None
    observed_exported_path: Path | None = None
    spawned_instance_id: str | None = None
    editor_kill_rc: int | None = None
    unexport_rc: int | None = None

    with tempfile.TemporaryDirectory(prefix="pw-flatpak-project-") as tmpdir:
        project_dir = Path(tmpdir).resolve()
        probe_file = project_dir / fixture_name
        probe_file.write_text(f"{ui_marker}\n", encoding="utf-8")

        try:
            open_receipt = _trigger_open_fixture_in_editor_via_ui(
                app,
                project_dir,
                fixture_name,
                display_name,
                timeout=timeout,
            )

            deadline = time.monotonic() + timeout
            portal_content_verified = False
            matched_instance: dict | None = None
            atspi_receipt: dict = {
                "title_matched": False,
                "marker_matched": False,
                "observed_titles": [],
                "matched_app_names": [],
            }

            while time.monotonic() < deadline:
                if observed_doc_id is None:
                    current_docs = _list_portal_documents(flatpak_bin, app_id, env)
                    for doc_id, origin in current_docs.items():
                        if doc_id in pre_docs:
                            continue
                        try:
                            if Path(origin).resolve() == probe_file:
                                candidate = Path(f"/run/user/{uid}/doc/{doc_id}/{fixture_name}")
                                exported, validated_id = _validate_exported_path(
                                    f"{candidate}\n".encode("utf-8"),
                                    probe_file,
                                    uid,
                                )
                                observed_doc_id = validated_id
                                observed_exported_path = exported
                                break
                        except OSError:
                            continue

                if observed_exported_path is not None and not portal_content_verified:
                    try:
                        content = observed_exported_path.read_text(encoding="utf-8")
                    except OSError as error:
                        raise CaseFailed(
                            f"UI-exported flatpak document path is unreadable: {error}"
                        ) from None
                    if ui_marker not in content:
                        raise CaseFailed("UI-exported flatpak document content did not match fixture marker")
                    portal_content_verified = True

                if portal_content_verified:
                    for instance in _list_flatpak_instances(flatpak_bin, app_id, env):
                        try:
                            result = _inspect_flatpak_editor_atspi(app, instance, fixture_name, ui_marker)
                        except CaseUnavailable:
                            continue
                        if result["marker_matched"]:
                            matched_instance = instance
                            atspi_receipt = result
                            if instance["instance_id"] not in pre_instance_ids:
                                spawned_instance_id = instance["instance_id"]
                            break
                if matched_instance is not None:
                    break
                time.sleep(0.2)

            if observed_doc_id is None or not portal_content_verified:
                failure = CaseFailed("installed app Open in Flatpak editor did not export the fixture via xdg-document-portal")
                failure.observations = {"open_receipt": open_receipt, "portal_content_verified": portal_content_verified,
                                        "selected_editor_marker_seen": matched_instance is not None}
                raise failure
            if matched_instance is None:
                raise CaseFailed(
                    f"no confined {app_id!r} editor displayed the unique forwarded file marker"
                )
        finally:
            editor_instance_gone = spawned_instance_id is None
            try:
                if spawned_instance_id is not None:
                    editor_kill_rc = _kill_flatpak_instance(flatpak_bin, spawned_instance_id, env)
                    if editor_kill_rc == 0:
                        gone_deadline = time.monotonic() + 2.0
                        while time.monotonic() < gone_deadline:
                            running_ids = {inst["instance_id"] for inst in _list_flatpak_instances(flatpak_bin, app_id, env)}
                            if spawned_instance_id not in running_ids:
                                editor_instance_gone = True
                                break
                            time.sleep(0.1)
            finally:
                if observed_doc_id is not None:
                    unexport_rc = _unexport_portal_document(flatpak_bin, observed_doc_id, env)

    if observed_doc_id is not None and unexport_rc != 0:
        raise CaseFailed(
            f"flatpak document-unexport failed after UI open for doc_id={observed_doc_id!r}: rc={unexport_rc}"
        )
    if spawned_instance_id is not None and (editor_kill_rc != 0 or not editor_instance_gone):
        raise CaseFailed(
            f"flatpak kill failed to stop started editor instance={spawned_instance_id!r}: "
            f"rc={editor_kill_rc} gone={editor_instance_gone}"
        )

    return {
        "app_id": app_id,
        "preset": selected_editor.get("preset"),
        "display_name": display_name,
        "doc_id": observed_doc_id,
        "exported_path": str(observed_exported_path),
        "portal_content_verified": portal_content_verified,
        "instance": matched_instance,
        "editor_atspi": atspi_receipt,
        "settings": settings_receipt,
        "open_action": open_receipt,
        "editor_kill_rc": editor_kill_rc,
        "unexport_rc": unexport_rc,
    }


def execute_flatpak_file_forwarding(binding: dict, root: Path) -> dict:
    """Exercise Flatpak document-portal forwarding end-to-end from the real installed app.

    Per Decisions 080/081/083/261:
    - Returns 'unverified' if flatpak, a catalog Flatpak editor .desktop entry, the
      document portal, or native AT-SPI is unavailable on the guest (or if a native
      CLI shadows the Flatpak editor).
    - Launches the real InstalledApp, verifies /health == 200, validates a direct
      flatpak document-export -> read -> document-unexport round-trip, and then
      selects the Flatpak editor in Settings, opens a fixture file from the installed
      app into the confined Flatpak editor, verifies forwarded file/content arrival,
      and cleans up both the launched editor instance and the portal grant.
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

    selected_editor = _select_flatpak_editor(editor_entries)
    marker = f"pw-flatpak-marker-{secrets.token_hex(8)}"
    observations: dict = {
        "flatpak_bin": flatpak_bin,
        "selected_editor": selected_editor,
        "sub_assertions": {
            "installed_app_launch_and_health": "not_run",
            "flatpak_editor_desktop_entry": "passed",
            "flatpak_document_portal_roundtrip": "not_run",
            "installed_app_open_in_flatpak_editor_ui": "not_run",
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

            observations["ui_editor_forwarding"] = _exercise_installed_app_flatpak_editor_ui(
                app,
                flatpak_bin,
                selected_editor,
                env,
                os.getuid(),
            )
            observations["sub_assertions"]["installed_app_open_in_flatpak_editor_ui"] = "passed"
            status = "passed"
    except CaseUnavailable as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        if observations["sub_assertions"]["installed_app_open_in_flatpak_editor_ui"] == "not_run":
            observations["sub_assertions"]["installed_app_open_in_flatpak_editor_ui"] = f"unverified: {error}"
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        if observations["sub_assertions"]["flatpak_document_portal_roundtrip"] == "passed":
            observations["sub_assertions"]["installed_app_open_in_flatpak_editor_ui"] = "failed"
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
