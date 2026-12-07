"""Select an installed editor and observe its delivered document through desktop accessibility."""
from __future__ import annotations

from pathlib import Path
import shutil
import subprocess
import time

from ..app import InstalledApp, session_environment
from ..desktop_menu_notifications import _click_x11_point, _control_center, _find_x11_window_id
from ..desktop_ui import DesktopUI, retry_inventory
from ..process import run
from ..profile_observer import project_for_owned_root
from ..records import CaseFailed, CaseUnavailable
from ..ui_adapter import dismiss_first_run_gate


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
    focus_only: bool = False,
    click_option: bool = False,
) -> str:
    """Poll the installed app's live AT-SPI tree until a matching visible control activates."""
    deadline = time.monotonic() + timeout
    last_scan = {}
    matched = {}
    while ui.app.process.poll() is None and time.monotonic() < deadline:
        scan_deadline = min(deadline, time.monotonic() + 3.0)
        count = 0
        try:
            for _identity, window in ui.windows(scan_deadline):
                for node in ui.descendants(window, scan_deadline):
                    count += 1
                    try:
                        if node.getRole() not in roles:
                            continue
                        name = (node.name or "").strip()
                        if not name or not matcher(name):
                            continue
                        matched = {"name":name, "role":node.getRoleName(), "states":list(map(int,node.getState().getStates())), "visible":ui.visible(node), "actions":node.queryAction().nActions}
                        if not ui.visible(node):
                            if ui.visible(node, require_showing=False):
                                node.queryComponent().scrollTo(ui.api.SCROLL_ANYWHERE)
                            continue
                        if focus_only:
                            if node.queryComponent().grabFocus():
                                return name
                        elif _activate_node(node):
                            return name
                        elif click_option:
                            session = ui.app.observations["session"]
                            point = _control_center(ui, node)
                            tool = shutil.which("xdotool")
                            matched.update(point=point, tool=tool, session_type=session.get("Type"), identity=_identity)
                            if point and tool and session.get("Type") == "x11":
                                env = session_environment(session)
                                wid = _find_x11_window_id(env, tool, [_identity["pid"]])
                                def xinfo(args):
                                    return subprocess.run([tool,*args],env=env,text=True,capture_output=True,timeout=4).stdout.strip()
                                matched.update(wid=wid, active=xinfo(["getactivewindow"]), geometry=xinfo(["getwindowgeometry","--shell",wid]) if wid else None)
                                if _click_x11_point(env, tool, point, window_id=wid, session=session):
                                    return name
                    except Exception as error:
                        if retry_inventory(ui.app, error):
                            continue
                        raise
        except CaseUnavailable as error:
            last_scan = {"reason":str(error), "nodes":count}
        except Exception as error:
            if not retry_inventory(ui.app, error):
                raise
        time.sleep(0.15)
    error = CaseUnavailable(f"flatpak-ui-control-unavailable:{description}")
    error.observations = {"last_scan":last_scan, "matched":matched, "nodes":count}
    raise error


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
            click_option=True,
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
                {push_role},
                lambda name: name == fixture_name or name.startswith(f"{fixture_name} "),
                timeout=timeout,
                description=f"file tree row {fixture_name}",
                focus_only=True,
            )
        )
        # Focusing the file row exposes its own overflow control without opening the document.
        actions.append(_wait_and_activate(
            ui, {push_role, ui.api.ROLE_COMBO_BOX}, lambda name: name == f"More actions for {fixture_name}",
            timeout=10.0, description=f"More actions for {fixture_name}",
        ))
        actions.append(_wait_and_activate(
            ui, {menu_item_role}, lambda name: name == "Open in",
            timeout=10.0, description="Open in submenu",
        ))

        editor_item = _wait_and_activate(
            ui,
            {menu_item_role},
            lambda name: name == display_name,
            timeout=10.0,
            description=f"Open in editor item {display_name}",
        )
        actions.append(editor_item)

    return {
        "project_id": project_id,
        "editor_menu_item": editor_item,
        "actions": actions,
    }


def _inspect_flatpak_editor_atspi(
    app: InstalledApp,
    instance_pids: set[int],
    fixture_name: str,
    expected_marker: str,
) -> dict:
    """Inspect the AT-SPI windows belonging to the selected Flatpak instance."""
    title_matched = False
    marker_matched = False
    observed_titles: list[str] = []
    matched_app_names: list[str] = []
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
            if pid <= 1 or pid not in instance_pids:
                continue
            app_name = (getattr(application, "name", "") or "").strip()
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

def editor_failure_notice(app, display_name):
    title = f"Could not complete “{display_name}”"
    with DesktopUI(app) as ui:
        ui.click("Painted Wolf Code")
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline:
            for _, window in ui.windows(deadline):
                for node in ui.descendants(window, deadline):
                    if node.getRole() != ui.api.ROLE_LIST_ITEM or title not in (node.name or ""):
                        continue
                    for child in ui.descendants(node, deadline):
                        if child.getRole() == ui.api.ROLE_PUSH_BUTTON and child.name == "Show details":
                            _activate_node(child)
                            break
                    time.sleep(.2)
                    return (node.name or "")[:700]
            time.sleep(.1)
    return None
