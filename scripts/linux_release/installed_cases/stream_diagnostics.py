"""Scope the desktop's documented restart-applied logging preference to one installed case."""
from contextlib import contextmanager
import json
import os
from pathlib import Path
import stat
import time

from .app import InstalledApp
from .desktop_ui import DesktopUI, retry_inventory
from .records import CaseUnavailable
from .ui_adapter import _activate_control, dismiss_first_run_gate


def diagnostic_checkbox(ui):
    deadline = time.monotonic() + 45
    visited = set()
    while time.monotonic() < deadline:
        controls = {}
        try:
            for _, window in ui.windows(deadline):
                for node in ui.descendants(window, deadline):
                    name = node.name
                    if name not in {'Full debug logging', 'Diagnostics', 'Advanced', 'Settings'}:
                        continue
                    role = node.getRole()
                    if name == 'Full debug logging':
                        if role == ui.api.ROLE_CHECK_BOX and ui.visible(node, require_showing=False):
                            return node
                    elif role in (ui.api.ROLE_PUSH_BUTTON, ui.api.ROLE_PAGE_TAB) and ui.visible(node):
                        controls.setdefault(name, []).append(node)
        except Exception as error:
            if not retry_inventory(ui.app, error):
                raise
        for name in ('Diagnostics', 'Advanced', 'Settings'):
            nodes = controls.get(name, [])
            if name in visited or len(nodes) != 1:
                continue
            visited.add(name)
            node = nodes[0]
            if name == 'Settings' and node.getState().contains(ui.api.STATE_EXPANDED):
                break
            if not _activate_control(node):
                raise CaseUnavailable(f'installed desktop refused the {name} settings control')
            break
        time.sleep(.1)
    raise CaseUnavailable(f'installed desktop diagnostics checkbox was unavailable after {sorted(visited)}')


def saved_diagnostics():
    path = Path.home() / '.config/paintedwolf/app-state-v1' / ('debug'.encode().hex() + '.json')
    try:
        info = path.lstat()
    except FileNotFoundError:
        return False
    if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_size > 8192:
        raise CaseUnavailable('installed diagnostic preference has an unexpected file identity')
    envelope = json.loads(path.read_bytes())
    if envelope.get('key') != 'debug' or not isinstance(envelope.get('value'), dict):
        raise CaseUnavailable('installed diagnostic preference has an unexpected envelope')
    return envelope['value'].get('fullDebugLogging', False) is True


@contextmanager
def preference_control(binding):
    with InstalledApp(binding) as app, DesktopUI(app) as ui:
        dismiss_first_run_gate(ui)
        yield ui, diagnostic_checkbox(ui)


def set_diagnostics(ui, node, enabled):
    if node.getState().contains(ui.api.STATE_CHECKED) != enabled and not _activate_control(node):
        raise CaseUnavailable('installed desktop refused its diagnostics checkbox')
    deadline = time.monotonic() + 8
    while time.monotonic() < deadline:
        if node.getState().contains(ui.api.STATE_CHECKED) == enabled and saved_diagnostics() == enabled:
            return
        time.sleep(.1)
    raise CaseUnavailable('installed diagnostics preference did not persist the selected state')


@contextmanager
def desktop_performance_capture(binding):
    restore = False
    try:
        with preference_control(binding) as (ui, node):
            restore = not node.getState().contains(ui.api.STATE_CHECKED)
            set_diagnostics(ui, node, True)
        yield
    finally:
        if restore:
            with preference_control(binding) as (ui, node):
                set_diagnostics(ui, node, False)
