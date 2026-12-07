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
import time

from .app import InstalledApp, session_environment
from .desktop_ui import DesktopUI, interactive_window, owned_process, retry_inventory
from .process import run
from .profile_observer import project_for_owned_root
from .records import CaseFailed, CaseUnavailable, retain
from .ui_adapter import dismiss_first_run_gate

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

# Linux desktop IDs recognized by lycaon-den/src-tauri/src/detect_editors/catalog.rs.
_CATALOG_FLATPAK_EDITORS: dict[str, dict[str, str]] = {
    "org.gnome.TextEditor.desktop": {
        "preset": "gnome-text-editor",
        "display_name": "GNOME Text Editor",
        "linux_cli": "gnome-text-editor",
    },
    "com.visualstudio.code.desktop": {
        "preset": "vscode",
        "display_name": "VS Code",
        "linux_cli": "code",
    },
    "com.visualstudio.code.insiders.desktop": {
        "preset": "vscode-insiders",
        "display_name": "VS Code Insiders",
        "linux_cli": "code-insiders",
    },
    "com.vscodium.codium.desktop": {
        "preset": "vscodium",
        "display_name": "VSCodium",
        "linux_cli": "codium",
    },
    "com.sublimetext.three.desktop": {
        "preset": "sublime",
        "display_name": "Sublime Text",
        "linux_cli": "subl",
    },
    "dev.zed.Zed.desktop": {
        "preset": "zed",
        "display_name": "Zed",
        "linux_cli": "zed",
    },
    "org.kde.kate.desktop": {
        "preset": "kate",
        "display_name": "Kate",
        "linux_cli": "kate",
    },
    "com.jetbrains.IntelliJ-IDEA-Community.desktop": {
        "preset": "intellij-idea",
        "display_name": "IntelliJ IDEA",
        "linux_cli": "idea",
    },
    "com.jetbrains.IntelliJ-IDEA-Ultimate.desktop": {
        "preset": "intellij-idea",
        "display_name": "IntelliJ IDEA",
        "linux_cli": "idea",
    },
    "com.jetbrains.PyCharm-Community.desktop": {
        "preset": "pycharm",
        "display_name": "PyCharm",
        "linux_cli": "pycharm",
    },
    "com.jetbrains.PyCharm-Professional.desktop": {
        "preset": "pycharm",
        "display_name": "PyCharm",
        "linux_cli": "pycharm",
    },
    "com.jetbrains.WebStorm.desktop": {
        "preset": "webstorm",
        "display_name": "WebStorm",
        "linux_cli": "webstorm",
    },
    "com.jetbrains.GoLand.desktop": {
        "preset": "goland",
        "display_name": "GoLand",
        "linux_cli": "goland",
    },
    "com.jetbrains.CLion.desktop": {
        "preset": "clion",
        "display_name": "CLion",
        "linux_cli": "clion",
    },
    "com.jetbrains.Rider.desktop": {
        "preset": "rider",
        "display_name": "Rider",
        "linux_cli": "rider",
    },
    "com.jetbrains.PhpStorm.desktop": {
        "preset": "phpstorm",
        "display_name": "PhpStorm",
        "linux_cli": "phpstorm",
    },
    "com.jetbrains.RubyMine.desktop": {
        "preset": "rubymine",
        "display_name": "RubyMine",
        "linux_cli": "rubymine",
    },
    "com.google.AndroidStudio.desktop": {
        "preset": "android-studio",
        "display_name": "Android Studio",
        "linux_cli": "studio",
    },
}

_OPEN_IN_BUTTON_LABELS = ("Open in\u2026", "Open in...")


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
                        catalog_meta = _CATALOG_FLATPAK_EDITORS.get(desktop_file.name)
                        entry = {
                            "desktop_file": str(desktop_file),
                            "desktop_id": desktop_file.name,
                            **parsed,
                            "catalog_supported": catalog_meta is not None,
                        }
                        if catalog_meta is not None:
                            entry.update(catalog_meta)
                        found.append(entry)
                    break
    return found


def _select_flatpak_editor(entries: list[dict], *, path_env: str | None = None) -> dict:
    """Prefer a catalog-supported Flatpak editor that is not shadowed by a native CLI."""
    annotated: list[dict] = []
    for raw in entries:
        entry = dict(raw)
        desktop_id = entry.get("desktop_id") or Path(str(entry.get("desktop_file") or "")).name
        if "catalog_supported" not in entry:
            meta = _CATALOG_FLATPAK_EDITORS.get(desktop_id)
            entry["desktop_id"] = desktop_id
            entry["catalog_supported"] = meta is not None
            if meta is not None:
                entry.update(meta)
        linux_cli = entry.get("linux_cli") or ""
        shadowed = bool(linux_cli and shutil.which(linux_cli, path=path_env))
        entry["shadowed_by_native_cli"] = shadowed
        annotated.append(entry)

    for entry in annotated:
        if entry["catalog_supported"] and not entry["shadowed_by_native_cli"]:
            return entry
    for entry in annotated:
        if entry["catalog_supported"]:
            return entry
    return annotated[0]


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
    unexport_res = subprocess.run(
        [flatpak_bin, "document-unexport", "--doc-id", doc_id],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        env=env,
        timeout=10,
        check=False,
    )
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
            [flatpak_bin, "documents", app_id],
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
    except subprocess.TimeoutExpired:
        return []
    if res.returncode != 0:
        return []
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


def _cmdline_contains_path(pids: list[int], expected_path: str) -> bool:
    for pid in pids:
        if pid <= 1:
            continue
        try:
            raw = Path(f"/proc/{pid}/cmdline").read_bytes()
        except OSError:
            continue
        args = [chunk.decode("utf-8", errors="replace") for chunk in raw.split(b"\0") if chunk]
        if any(expected_path in arg for arg in args):
            return True
    return False


def _match_accessible_label(raw_name: str | None, expected: str) -> bool:
    cleaned = (raw_name or "").strip().lstrip("\u2713").strip()
    return cleaned == expected or cleaned.startswith(f"{expected} ")


def _activate_node(node) -> bool:
    try:
        action = node.queryAction()
        return action.nActions >= 1 and action.doAction(0) is True
    except Exception:
        return False


def _wait_and_activate(
    ui: DesktopUI,
    roles: set[int],
    matcher,
    *,
    timeout: float = 15.0,
    description: str,
) -> str:
    """Poll the installed app's live AT-SPI tree until a matching visible control activates."""
    deadline = time.monotonic() + timeout
    while ui.app.process.poll() is None and time.monotonic() < deadline:
        scan_deadline = min(deadline, time.monotonic() + 3.0)
        try:
            for _identity, window in ui.windows(scan_deadline):
                for node in ui.descendants(window, scan_deadline):
                    try:
                        if not ui.visible(node):
                            continue
                        if node.getRole() not in roles:
                            continue
                        name = (node.name or "").strip()
                        if name and matcher(name):
                            if _activate_node(node):
                                return name
                    except Exception as error:
                        if retry_inventory(ui.app, error):
                            continue
                        raise
        except CaseUnavailable:
            pass
        except Exception as error:
            if not retry_inventory(ui.app, error):
                raise
        time.sleep(0.15)
    raise CaseUnavailable(f"flatpak-ui-control-unavailable:{description}")


def _select_external_editor_via_ui(app: InstalledApp, display_name: str, *, timeout: float = 25.0) -> dict:
    """Configure Settings -> Editor -> External editor to `display_name` via AT-SPI."""
    actions: list[str] = []
    with DesktopUI(app) as ui:
        actions.extend(dismiss_first_run_gate(ui, timeout=timeout))
        push_role = ui.api.ROLE_PUSH_BUTTON
        combo_role = ui.api.ROLE_COMBO_BOX
        option_roles = {
            role
            for role in (
                getattr(ui.api, "ROLE_LIST_ITEM", None),
                getattr(ui.api, "ROLE_OPTION", None),
                getattr(ui.api, "ROLE_TOGGLE_BUTTON", None),
                getattr(ui.api, "ROLE_MENU_ITEM", None),
            )
            if role is not None
        }
        tab_roles = {
            role
            for role in (push_role, getattr(ui.api, "ROLE_PAGE_TAB", None), getattr(ui.api, "ROLE_LIST_ITEM", None))
            if role is not None
        }

        # Open Settings -> Editor tab -> External editor select -> choose display_name.
        actions.append(
            _wait_and_activate(
                ui,
                {push_role},
                lambda name: name == "Settings",
                timeout=timeout,
                description="Settings",
            )
        )
        actions.append(
            _wait_and_activate(
                ui,
                tab_roles,
                lambda name: name == "Editor",
                timeout=timeout,
                description="Editor",
            )
        )
        actions.append(
            _wait_and_activate(
                ui,
                {combo_role, push_role},
                lambda name: _match_accessible_label(name, "External editor"),
                timeout=timeout,
                description="External editor",
            )
        )
        selected_label = _wait_and_activate(
            ui,
            option_roles,
            lambda name: _match_accessible_label(name, display_name),
            timeout=timeout,
            description=f"External editor option {display_name}",
        )
        actions.append(selected_label)
        try:
            actions.append(
                _wait_and_activate(
                    ui,
                    {push_role},
                    lambda name: name == "Close settings",
                    timeout=5.0,
                    description="Close settings",
                )
            )
        except CaseUnavailable:
            pass
    return {"selected_editor_label": selected_label, "actions": actions}


def _trigger_open_fixture_in_editor_via_ui(
    app: InstalledApp,
    project_dir: Path,
    fixture_name: str,
    display_name: str,
    *,
    timeout: float = 30.0,
) -> dict:
    """Open fixture project in Painted Wolf and click Open in -> display_name on fixture_name."""
    opened = run(app.binding, "pw", ["open", str(project_dir)], timeout=30)
    if opened["exit_code"] or opened["timed_out"] or opened["output_limit"]:
        raise CaseFailed(
            f"installed CLI refused fixture project: rc={opened['exit_code']} timed_out={opened['timed_out']}"
        )

    project_id: str | None = None
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        proj = project_for_owned_root(app, project_dir)
        if proj is not None:
            project_id = proj["project_id"]
            break
        time.sleep(0.1)
    if project_id is None:
        raise CaseUnavailable("flatpak-fixture-project-not-registered-in-installed-app")

    actions: list[str] = []
    with DesktopUI(app) as ui:
        push_role = ui.api.ROLE_PUSH_BUTTON
        menu_item_role = ui.api.ROLE_MENU_ITEM
        file_row_roles = {
            role
            for role in (
                push_role,
                getattr(ui.api, "ROLE_TREE_ITEM", None),
                getattr(ui.api, "ROLE_LIST_ITEM", None),
                getattr(ui.api, "ROLE_TABLE_CELL", None),
                getattr(ui.api, "ROLE_LABEL", None),
            )
            if role is not None
        }
        mode_roles = {
            role
            for role in (
                push_role,
                getattr(ui.api, "ROLE_PAGE_TAB", None),
                getattr(ui.api, "ROLE_TOGGLE_BUTTON", None),
            )
            if role is not None
        }

        try:
            actions.append(
                _wait_and_activate(
                    ui,
                    mode_roles,
                    lambda name: name == "Files",
                    timeout=10.0,
                    description="Files",
                )
            )
        except CaseUnavailable:
            pass

        actions.append(
            _wait_and_activate(
                ui,
                file_row_roles,
                lambda name: name == fixture_name or name.startswith(f"{fixture_name} "),
                timeout=timeout,
                description=f"file tree row {fixture_name}",
            )
        )

        # Prefer the file's 'More actions for <fixture_name>' -> 'Open in' -> '<display_name>' menu;
        # fall back to a directly visible 'Open in…' button if the file opens as an info card.
        used_direct_open_in = False
        try:
            actions.append(
                _wait_and_activate(
                    ui,
                    {push_role},
                    lambda name: name == f"More actions for {fixture_name}",
                    timeout=10.0,
                    description=f"More actions for {fixture_name}",
                )
            )
            actions.append(
                _wait_and_activate(
                    ui,
                    {menu_item_role},
                    lambda name: _match_accessible_label(name, "Open in"),
                    timeout=10.0,
                    description="Open in submenu",
                )
            )
        except CaseUnavailable:
            actions.append(
                _wait_and_activate(
                    ui,
                    {push_role},
                    lambda name: name in _OPEN_IN_BUTTON_LABELS,
                    timeout=10.0,
                    description="Open in button",
                )
            )
            used_direct_open_in = True

        editor_item = _wait_and_activate(
            ui,
            {menu_item_role},
            lambda name: _match_accessible_label(name, display_name),
            timeout=10.0,
            description=f"Open in editor item {display_name}",
        )
        actions.append(editor_item)

    return {
        "project_id": project_id,
        "editor_menu_item": editor_item,
        "used_direct_open_in": used_direct_open_in,
        "actions": actions,
    }


def _inspect_flatpak_editor_atspi(
    app: InstalledApp,
    instance_pids: set[int],
    fixture_name: str,
    expected_marker: str,
    display_name: str,
) -> dict:
    """Inspect non-Painted-Wolf AT-SPI windows for the launched Flatpak editor's title and text."""
    title_matched = False
    marker_matched = False
    observed_titles: list[str] = []
    matched_app_names: list[str] = []
    display_lower = display_name.lower()
    with DesktopUI(app) as ui:
        desktop = ui.api.Registry.getDesktop(0)
        app_count = min(max(int(desktop.childCount), 0), 256)
        for idx in range(app_count):
            application = desktop[idx]
            if application is None:
                continue
            try:
                pid = int(application.get_process_id())
            except Exception:
                pid = -1
            if pid > 1 and owned_process(pid, app):
                continue
            app_name = (getattr(application, "name", "") or "").strip()
            pid_matches = pid in instance_pids
            name_matches = bool(app_name) and (
                display_lower in app_name.lower() or "texteditor" in app_name.lower() or "editor" in app_name.lower()
            )
            if not pid_matches and not name_matches:
                continue
            if app_name and app_name not in matched_app_names:
                matched_app_names.append(app_name)
            win_count = min(max(int(application.childCount), 0), 32)
            for w_idx in range(win_count):
                window = application[w_idx]
                if window is None:
                    continue
                win_name = (getattr(window, "name", "") or "").strip()
                if win_name:
                    observed_titles.append(win_name)
                    if fixture_name in win_name:
                        title_matched = True
                # Bounded traversal of the editor window to read accessible text nodes.
                pending, visited = [(window, 0)], 0
                while pending and visited < 512:
                    node, depth = pending.pop()
                    visited += 1
                    if node is None:
                        continue
                    try:
                        text_iface = node.queryText()
                        char_count = int(text_iface.characterCount)
                        if 0 < char_count <= 65536:
                            snippet = text_iface.getText(0, min(char_count, 8192))
                            if expected_marker in snippet:
                                marker_matched = True
                                break
                    except Exception:
                        pass
                    if depth < 24:
                        try:
                            child_count = min(max(int(node.childCount), 0), 128)
                            pending.extend((node[c], depth + 1) for c in range(child_count))
                        except Exception:
                            pass
                if marker_matched:
                    break
            if marker_matched:
                break
    return {
        "title_matched": title_matched,
        "marker_matched": marker_matched,
        "observed_titles": observed_titles[:10],
        "matched_app_names": matched_app_names[:10],
    }


def _kill_flatpak_instance(flatpak_bin: str, instance_id: str, env: dict[str, str]) -> int:
    res = subprocess.run(
        [flatpak_bin, "kill", instance_id],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        env=env,
        timeout=10,
        check=False,
    )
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
            cmdline_matched = False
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

                instances = _list_flatpak_instances(flatpak_bin, app_id, env)
                if instances:
                    new_instances = [
                        row for row in instances if row["instance_id"] not in pre_instance_ids
                    ]
                    matched_instance = new_instances[0] if new_instances else instances[0]
                    if new_instances and spawned_instance_id is None:
                        spawned_instance_id = new_instances[0]["instance_id"]

                if observed_exported_path is not None and matched_instance is not None:
                    pids = [
                        p
                        for p in (matched_instance.get("pid", 0), matched_instance.get("child_pid", 0))
                        if isinstance(p, int) and p > 1
                    ]
                    if _cmdline_contains_path(pids, str(observed_exported_path)):
                        cmdline_matched = True
                    try:
                        atspi_receipt = _inspect_flatpak_editor_atspi(
                            app,
                            set(pids),
                            fixture_name,
                            ui_marker,
                            display_name,
                        )
                    except CaseUnavailable:
                        pass
                    if portal_content_verified and (
                        atspi_receipt["marker_matched"]
                        or (atspi_receipt["title_matched"] and cmdline_matched)
                    ):
                        break
                time.sleep(0.2)

            if observed_doc_id is None or not portal_content_verified:
                raise CaseFailed(
                    "installed app Open in Flatpak editor did not export the fixture via xdg-document-portal"
                )
            if matched_instance is None:
                raise CaseFailed(
                    f"installed app Open in Flatpak editor did not launch confined instance for {app_id!r}"
                )
            if not (
                atspi_receipt["marker_matched"]
                or (atspi_receipt["title_matched"] and cmdline_matched)
            ):
                raise CaseFailed(
                    "confined Flatpak editor did not observe the forwarded fixture file/content "
                    f"(title_matched={atspi_receipt['title_matched']}, "
                    f"marker_matched={atspi_receipt['marker_matched']}, "
                    f"cmdline_matched={cmdline_matched}, "
                    f"titles={atspi_receipt['observed_titles']!r})"
                )
        finally:
            if spawned_instance_id is not None:
                editor_kill_rc = _kill_flatpak_instance(flatpak_bin, spawned_instance_id, env)
            if observed_doc_id is not None:
                unexport_rc = _unexport_portal_document(flatpak_bin, observed_doc_id, env)

    if observed_doc_id is not None and unexport_rc != 0:
        raise CaseFailed(
            f"flatpak document-unexport failed after UI open for doc_id={observed_doc_id!r}: rc={unexport_rc}"
        )

    return {
        "app_id": app_id,
        "preset": selected_editor.get("preset"),
        "display_name": display_name,
        "doc_id": observed_doc_id,
        "exported_path": str(observed_exported_path),
        "portal_content_verified": portal_content_verified,
        "instance": matched_instance,
        "cmdline_matched": cmdline_matched,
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
