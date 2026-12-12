"""Handle installed Linux vault startup: unattended identity_service boot, actionable outage fail-closed, and legacy form preservation."""
from __future__ import annotations

import os
from pathlib import Path
import secrets
import re
import time

from .app import process_identity
from .desktop_ui import accessibility_bus, owned_process, load_api
from .records import CaseUnavailable

_password = None
_password_owner = None


class _InventoryBound(ValueError):
    def __init__(self, visited, depth, children):
        super().__init__("installed accessible window exceeds its traversal bound")
        self.bound = {"visited": visited, "depth": depth, "child_count": children,
                      "max_visited": 4096, "max_depth": 64, "max_children": 1024}


class _Ready(Exception):
    """The owned engine became ready while its startup form was being inventoried."""


class _InventoryChanged(Exception):
    def __init__(self, visited, depth):
        self.counts = {'visited': visited, 'depth': depth, 'child_count': -1}
        self.identity = None


_OUTAGE_TITLE = 'vault identity service is unavailable'
_OUTAGE_PRESERVED = 'your encrypted credentials are preserved'


class _VaultServiceOutage(Exception):
    def __init__(self, retry_visible: bool, preserved_notice: bool):
        self.retry_visible = retry_visible
        self.preserved_notice = preserved_notice
        self.identity = None


def _node_text_lower(node) -> str:
    name = (getattr(node, 'name', '') or '').strip()
    if name:
        return name.lower()
    try:
        text_iface = node.queryText()
        count = int(text_iface.characterCount)
        if count > 0:
            return str(text_iface.getText(0, min(count, 256))).strip().lower()
    except Exception:
        pass
    return ''


def controls(window, api, deadline=None, ready=None):
    deadline = time.monotonic() + 15 if deadline is None else deadline
    pending, visited, fields, buttons = [(window, 0)], 0, {}, {}
    outage_seen, outage_retry, outage_preserved = False, False, False
    while pending:
        if ready is not None:
            ready()
        if time.monotonic() >= deadline:
            raise CaseUnavailable('normal native vault inventory deadline exceeded')
        node, depth = pending.pop()
        visited += 1
        if node is None:
            raise _InventoryChanged(visited, depth)
        children = node.childCount
        if type(children) is not int or not -1 <= children <= 1024 or visited > 4096 or depth > 64:
            raise _InventoryBound(visited, depth, children if type(children) is int else None)
        if children == -1:
            # An invalidated accessible cannot establish a complete form inventory.
            raise _InventoryChanged(visited, depth)
        role = node.getRole()
        state = node.getState()
        showing = state.contains(api.STATE_SHOWING)
        if showing:
            text_lower = _node_text_lower(node)
            if _OUTAGE_TITLE in text_lower:
                outage_seen = True
            if _OUTAGE_PRESERVED in text_lower:
                outage_preserved = True
            if role == api.ROLE_PUSH_BUTTON and state.contains(api.STATE_ENABLED) and (getattr(node, 'name', '') or '').strip().lower() == 'try again':
                outage_retry = True
        if role in {api.ROLE_PASSWORD_TEXT, api.ROLE_PUSH_BUTTON}:
            if showing and state.contains(api.STATE_ENABLED):
                name = node.name
                destination = fields if role == api.ROLE_PASSWORD_TEXT else buttons
                if name in {'App password', 'Confirm app password', 'Create vault', 'Unlock vault'}:
                    destination.setdefault(name, []).append(node)
        pending.extend((node[index], depth + 1) for index in range(children))
    if outage_seen:
        raise _VaultServiceOutage(outage_retry, outage_preserved)
    if not fields:
        return None
    create = set(fields) == {'App password', 'Confirm app password'} and 'Create vault' in buttons
    unlock = set(fields) == {'App password'} and 'Unlock vault' in buttons
    if create == unlock or any(len(rows) != 1 for rows in fields.values()):
        raise CaseUnavailable('installed vault form is not uniquely identifiable')
    button = 'Create vault' if create else 'Unlock vault'
    if len(buttons[button]) != 1:
        raise CaseUnavailable('installed vault action is not uniquely identifiable')
    return ('create' if create else 'unlock', {name: rows[0] for name, rows in fields.items()}, buttons[button][0])


def form(api, app, deadline=None, ready=None):
    deadline = time.monotonic() + 15 if deadline is None else deadline
    desktop = api.Registry.getDesktop(0)
    if not 0 <= desktop.childCount <= 256:
        raise ValueError('native accessibility application inventory exceeds its bound')
    matches = []
    for index in range(desktop.childCount):
        if time.monotonic() >= deadline:
            raise CaseUnavailable('normal native vault inventory deadline exceeded')
        if ready is not None:
            ready()
        application = desktop[index]
        if application is None:
            raise _InventoryChanged(0, 0)
        pid = application.get_process_id()
        if not owned_process(pid, app):
            continue
        before = process_identity(pid)
        count = application.childCount
        if type(count) is not int or not -1 <= count <= 64:
            failure = ValueError('installed accessibility window inventory exceeds its bound')
            failure.observations = {'window_count': count if type(count) is int else None, 'maximum': 64}
            raise failure
        if count == -1:
            error = _InventoryChanged(0, 0)
            error.identity = before
            raise error
        for offset in range(count):
            if time.monotonic() >= deadline:
                raise CaseUnavailable('normal native vault inventory deadline exceeded')
            window = application[offset]
            if window is None:
                error = _InventoryChanged(0, 0)
                error.identity = before
                raise error
            if window.getRole() not in {api.ROLE_FRAME, api.ROLE_DIALOG}:
                continue
            if not window.getState().contains(api.STATE_SHOWING):
                continue
            try:
                selected = controls(window, api, deadline, ready)
            except _InventoryChanged as error:
                error.identity = before
                raise
            except _VaultServiceOutage as error:
                error.identity = before
                raise
            if selected:
                matches.append((pid, before, selected))
        if process_identity(pid) != before or not owned_process(pid, app):
            raise ValueError('installed accessible application changed during form selection')
    if len(matches) > 1:
        raise CaseUnavailable('installed application exposes multiple vault forms')
    return matches[0] if matches else None


def complete(selected, owner: tuple) -> dict:
    global _password, _password_owner
    pid, identity, (mode, fields, button) = selected
    if mode not in {'create', 'unlock'} or process_identity(pid) != identity:
        raise ValueError('installed accessible vault owner changed before input')
    if mode == 'create':
        if _password is not None:
            raise CaseUnavailable('campaign already created a vault; preserving its existing custody')
        _password, _password_owner = secrets.token_urlsafe(32), owner
    elif _password is None or _password_owner != owner:
        raise CaseUnavailable('pre-existing password vault has no password owned by this campaign')
    try:
        for field in fields.values():
            if field.queryEditableText().setTextContents(_password) is not True:
                raise ValueError('native editable password field refused the fixed input')
        action = button.queryAction()
        if action.nActions != 1 or action.doAction(0) is not True:
            raise ValueError('native vault button refused its normal action')
        if process_identity(pid) != identity:
            raise ValueError('installed accessible vault owner changed during input')
    except Exception:
        # D-Bus or toolkit exception prose must never carry input values into evidence.
        raise CaseUnavailable('normal native vault form interaction is unavailable') from None
    return {'mode': mode, 'ui_identity': identity, 'password_in_evidence': False, 'normal_action': True}


def native_error(error):
    facts = {'phase': 'vault-form-inventory', 'exception_type': type(error).__name__}
    for name in ('domain', 'code'):
        value = getattr(error, name, None)
        if ((name == 'code' and type(value) is int and 0 <= value < 1 << 31)
                or (name == 'domain' and isinstance(value, str)
                    and re.fullmatch(r'[A-Za-z0-9_.:-]{1,128}', value))):
            facts[name] = value
    if 'domain' in facts:
        try:
            from gi.repository import Gio
            remote = Gio.DBusError.get_remote_error(error)
            if isinstance(remote, str) and re.fullmatch(r'[A-Za-z0-9_.]{1,128}', remote):
                facts['remote_error'] = remote
        except (ImportError, TypeError, AttributeError):
            pass
    frames, frame = [], error.__traceback__
    while frame is not None and len(frames) < 8:
        frames.append({'file': Path(frame.tb_frame.f_code.co_filename).name,
                       'function': frame.tb_frame.f_code.co_name, 'line': frame.tb_lineno})
        frame = frame.tb_next
    facts['stack'] = frames
    return facts


def onboard(app):
    deadline, acted, api = time.monotonic() + min(app.timeout, 60), False, None
    owner = (os.getuid(), str(Path.home()))
    next_readiness = 0.0

    def ready_during_inventory():
        nonlocal next_readiness
        now = time.monotonic()
        if now >= next_readiness:
            next_readiness = now + 0.1
            if app.try_ready():
                raise _Ready()

    with accessibility_bus(app.observations['session']):
        while time.monotonic() < deadline:
            if app.try_ready():
                return
            if api is None:
                try:
                    api = load_api()
                except CaseUnavailable:
                    time.sleep(0.1)
                    continue
            if not acted:
                try:
                    selected = form(api, app, deadline, ready_during_inventory)
                    if selected:
                        app.observations['onboarding'] = complete(selected, owner)
                        acted = True
                except _Ready:
                    return
                except _VaultServiceOutage as error:
                    app.observations['vault_service_outage'] = {
                        'custody_mode': 'unavailable',
                        'actionable_retry_visible': error.retry_visible,
                        'credentials_preserved_notice': error.preserved_notice,
                        'ui_identity': error.identity,
                    }
                    raise CaseUnavailable('vault-identity-service-unavailable') from None
                except _InventoryChanged as error:
                    app.require_running()
                    identity = error.identity
                    if (not isinstance(identity, dict) or process_identity(identity['pid']) != identity
                            or not owned_process(identity['pid'], app)):
                        raise ValueError('installed accessible owner changed during passive inventory retry') from None
                    app.observations['native_accessibility_last_retry'] = {
                        'phase': 'vault-form-inventory', 'exception_type': type(error).__name__,
                        'counts': error.counts, 'ui_identity': identity}
                    key = 'native_accessibility_inventory_retries'
                    app.observations[key] = app.observations.get(key, 0) + 1
                except IndexError as error:
                    app.observations['native_accessibility_last_retry'] = native_error(error)
                    key = 'native_accessibility_inventory_retries'
                    app.observations[key] = app.observations.get(key, 0) + 1
                except _InventoryBound as error:
                    app.observations['native_accessibility_error'] = {**native_error(error), 'bound': error.bound}
                    raise CaseUnavailable('normal native vault inventory exceeds its fixed traversal bound') from None
                except (ValueError, CaseUnavailable):
                    raise
                except Exception as error:
                    facts = native_error(error)
                    if facts.get('domain') in {'atspi_error', 'g-dbus-error-quark', 'g-io-error-quark'} and type(facts.get('code')) is int:
                        app.observations['native_accessibility_last_retry'] = facts
                        key = 'native_accessibility_inventory_retries'
                        app.observations[key] = app.observations.get(key, 0) + 1
                    else:
                        app.observations['native_accessibility_error'] = facts
                        raise CaseUnavailable('normal native vault accessibility is unavailable') from None
            time.sleep(0.1)
    app.require_running()
    raise CaseUnavailable('installed application did not finish its normal startup interaction')
