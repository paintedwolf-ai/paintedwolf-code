"""Identify installed Flatpak editor entries and host CLI precedence."""
from __future__ import annotations

import os
from pathlib import Path
import re
import shlex
import shutil

_APP_ID_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_-]*(?:\.[A-Za-z_][A-Za-z0-9_-]*){2,}$")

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
