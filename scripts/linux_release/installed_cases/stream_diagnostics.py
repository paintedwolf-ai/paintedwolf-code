"""Scope the desktop's documented restart-applied logging preference to one installed case."""
from contextlib import contextmanager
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


def set_diagnostics(binding, enabled):
    with InstalledApp(binding) as app, DesktopUI(app) as ui:
        dismiss_first_run_gate(ui)
        node = diagnostic_checkbox(ui)
        previous = node.getState().contains(ui.api.STATE_CHECKED)
        if previous == enabled:
            return previous
        if not _activate_control(node):
            raise CaseUnavailable('installed desktop refused its diagnostics checkbox')
        deadline = time.monotonic() + 8
        while time.monotonic() < deadline:
            if node.getState().contains(ui.api.STATE_CHECKED) == enabled:
                return previous
            time.sleep(.1)
        raise CaseUnavailable('installed diagnostics preference did not reach the selected state')


@contextmanager
def desktop_performance_capture(binding):
    previous = set_diagnostics(binding, True)
    try:
        yield
    finally:
        if not previous:
            set_diagnostics(binding, False)
