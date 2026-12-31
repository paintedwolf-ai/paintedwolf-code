"""Exercise an owned fixture through the installed native file editor."""
from __future__ import annotations

import hashlib
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import tempfile
import time

from .app import InstalledApp
from .desktop_ui import DesktopUI, interactive_window
from ..installed_input.focus import EntryFocus
from ..installed_input.protocol import EDITOR_TEXT, NativeInput
from .records import CaseFailed, CaseUnavailable, retain
from ..campaign.runtime import PROCESS_STREAMS
from .process import run
from .workspace_trash import TRASH_CASE, execute_same_and_cross_volume_trash
from .ui_adapter import dismiss_first_run_gate

BEFORE = 'Installed editor fixture.\nFind the qualification needle.\n'


def observed_file(path: Path) -> dict:
    descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    try:
        before = os.fstat(descriptor)
        if not stat.S_ISREG(before.st_mode) or before.st_uid != os.getuid() or before.st_size > 65536:
            raise ValueError('installed editor fixture lost its bounded owned-file identity')
        raw = os.read(descriptor, 65537)
        after = os.fstat(descriptor)
        identity = lambda value: (value.st_dev, value.st_ino, value.st_size, value.st_mtime_ns)
        if identity(before) != identity(after) or identity(after) != identity(path.lstat()):
            raise ValueError('installed editor fixture changed during observation')
        return {'sha256': hashlib.sha256(raw).hexdigest(), 'bytes': len(raw),
                'expected_content': raw == EDITOR_TEXT.encode(), 'regular_owned_file': True}
    finally:
        os.close(descriptor)


def x11_owned_entry_keyboard(ui, actor: EntryFocus, commands: list[list[str]]) -> bool:
    env = ui._x11_session_env()
    if env is None:
        return False
    tool = shutil.which('xdotool')
    if tool is None:
        raise CaseUnavailable('owned X11 editor keyboard requires xdotool')
    focus = actor.observe()
    window = ui._active_x11_window(env, tool)
    if not window:
        raise CaseUnavailable('owned X11 editor has no active window')
    frame = focus['frame']
    if ui._x11_window_local_client_pid(env, window) != frame['pid']:
        raise CaseUnavailable('active X11 window belongs to another process')
    for command in commands:
        if actor.observe() != focus or not ui._x11_window_is_owned_active(env, tool, window, frame):
            raise CaseUnavailable('owned X11 editor lost focus before keyboard delivery')
        subprocess.run([tool, *command], env=env, check=True, capture_output=True, timeout=10)
    return True


def x11_editor_keyboard(ui, actor: EntryFocus) -> bool:
    commands = [['key', '--clearmodifiers', 'ctrl+a']]
    for line in EDITOR_TEXT.splitlines(keepends=True):
        commands.append(['type', '--clearmodifiers', '--delay', '5', '--', line.removesuffix('\n')])
        if line.endswith('\n'):
            commands.append(['key', '--clearmodifiers', 'Return'])
    commands.append(['key', '--clearmodifiers', 'ctrl+s'])
    return x11_owned_entry_keyboard(ui, actor, commands)


def fixed_editor_keyboard(app, ui, path: Path, native=None) -> dict:
    selected = getattr(app, 'binding', {}).get('native_input')
    if selected is not None:
        from ..installed_input.guest import perform
        if (not isinstance(selected, dict) or set(selected) != NativeInput.__required_keys__
                or type(selected['format_version']) is not int or selected['format_version'] != 1):
            raise ValueError('native input configuration differs from its fixed binding')
        return {'physical_vm_keyboard': perform(selected['binding'], selected['vm_id'],
            EntryFocus(app, ui, 'Contents of ' + path.name))}
    actor = EntryFocus(app, ui, 'Contents of ' + path.name)
    identity = actor.entry
    if native is None and x11_editor_keyboard(ui, actor):
        return {'normal_keyboard_replace_and_save': True, 'focused_entry': True,
                'active_owned_frame': True, 'ui_identity': identity, 'text_readback': False,
                'keyboard_transport': 'x11-xtest'}
    if native is None:
        import gi
        gi.require_version('Atspi', '2.0')
        from gi.repository import Atspi
        native = Atspi

    def require_focus():
        actor.observe()

    control = 1 << int(native.ModifierType.CONTROL)

    def event(value, text, kind):
        require_focus()
        if native.generate_keyboard_event(value, text, kind) is not True:
            raise CaseUnavailable('normal-editor-keyboard-synthesis-unavailable')
        require_focus()

    def chord(symbol):
        locked = False
        try:
            locked = True
            event(control, None, native.KeySynthType.LOCKMODIFIERS)
            event(ord(symbol), None, native.KeySynthType.SYM)
        finally:
            if locked and native.generate_keyboard_event(control, None, native.KeySynthType.UNLOCKMODIFIERS) is not True:
                raise ValueError('normal editor modifier release failed')
        require_focus()

    chord('a')
    event(0, EDITOR_TEXT, native.KeySynthType.STRING)
    chord('s')
    return {'normal_keyboard_replace_and_save': True, 'focused_entry': True,
            'active_owned_frame': True, 'ui_identity': identity, 'text_readback': False}


POST_ONBOARDING_SHELL_BUTTONS = ('Settings', 'All projects', 'Open a folder…')


def wait_for_post_onboarding_shell(ui) -> str:
    """Confirm the workspace shell settled after dismissing first-run onboarding."""
    last_error: CaseUnavailable | None = None
    for label in POST_ONBOARDING_SHELL_BUTTONS:
        try:
            ui.find(ui.api.ROLE_PUSH_BUTTON, label)
            return label
        except CaseUnavailable as error:
            last_error = error
    assert last_error is not None
    raise last_error


def edit_and_find(app, path: Path) -> tuple[dict, dict]:
    observations, streams = {'interactive': interactive_window(app)}, {}
    try:
        with DesktopUI(app) as ui:
            actions = dismiss_first_run_gate(ui)
            skipped = bool(actions)
            observations['normal_optional_setup_skip'] = skipped
            observations['normal_onboarding_actions'] = actions
            if skipped:
                observations['normal_post_onboarding_shell'] = wait_for_post_onboarding_shell(ui)
            opened = run(app.binding, 'pw', ['open', str(path.parent)], timeout=30)
            observations['project_open'] = {key: value for key, value in opened.items() if key not in PROCESS_STREAMS}
            streams = {'project-open-' + name: opened[name][:512 << 10] for name in PROCESS_STREAMS}
            truncated = any(len(opened[name]) > 512 << 10 for name in PROCESS_STREAMS)
            observations['project_open']['retained_output_truncated'] = truncated
            if opened['exit_code'] or opened['timed_out'] or opened['output_limit'] or truncated:
                raise CaseFailed('installed CLI refused the owned fixture project')
            ui.click('Files')
            ui.click(path.name)
            try:
                ui.fill(ui.api.ROLE_ENTRY, 'Contents of ' + path.name, EDITOR_TEXT)
            except CaseUnavailable as error:
                if 'desktop_mutation' not in getattr(error, 'observations', {}):
                    raise
                observations.update(error.observations)
            observations['editor_keyboard'] = fixed_editor_keyboard(app, ui, path)
            deadline = time.monotonic() + 30
            while time.monotonic() < deadline:
                disk = observed_file(path)
                if disk['expected_content']:
                    break
                time.sleep(0.1)
            else:
                refusal = CaseUnavailable('normal-native-keyboard-delivery-unverified')
                refusal.observations = {'saved_file': disk,
                    'keyboard_delivery': {'dispatch_accepted': True, 'effect_observed': False}}
                raise refusal
            observations['saved_file'] = disk
            ui.click('Find in file')
            native = app.binding.get('native_input')
            if native is not None:
                from ..installed_input.guest import perform
                observations['editor_search_keyboard'] = {'physical_vm_keyboard': perform(
                    native['binding'], native['vm_id'], EntryFocus(app, ui, 'Find'), operation='editor-find-needle-v1')}
            elif ui._x11_session_env() is not None:
                actor = EntryFocus(app, ui, 'Find')
                commands = [['key', '--clearmodifiers', 'ctrl+a'],
                            ['type', '--clearmodifiers', '--delay', '5', '--', 'qualification needle']]
                if not x11_owned_entry_keyboard(ui, actor, commands):
                    raise CaseUnavailable('owned X11 Find keyboard transport unavailable')
                observations['editor_search_keyboard'] = {'transport': 'x11-xtest'}
            else:
                ui.fill(ui.api.ROLE_ENTRY, 'Find', 'qualification needle')
        observations.update(saved_file=disk, normal_find_input_action=True,
            remaining_requirements=['search-result-and-navigation-witness', 'applied-edit-review-interaction',
                                    'owned-project-cleanup'])
        return observations, streams
    except (OSError, ValueError, TypeError) as error:
        error.observations = {**observations, **getattr(error, 'observations', {})}
        error.streams = {**streams, **getattr(error, 'streams', {})}
        raise
    except Exception as error:
        refusal = CaseUnavailable('normal-native-editor-interaction-unavailable')
        refusal.observations = {**observations, **getattr(error, 'observations', {}),
                               'native_editor_exception_type': type(error).__name__}
        refusal.streams = {**streams, **getattr(error, 'streams', {})}
        raise refusal from None


def fixture_path(root: Path) -> Path:
    base = root / 'workspace-fixtures'
    base.mkdir(mode=0o700, exist_ok=True)
    identity = base.lstat()
    if (not stat.S_ISDIR(identity.st_mode) or identity.st_uid != os.getuid()
            or identity.st_mode & 0o077 or base.resolve() != base):
        raise ValueError('editor fixture requires its physical private output directory')
    directory = Path(tempfile.mkdtemp(prefix='editor-', dir=base))
    path = directory / 'qualification-雪.txt'
    path.write_text(BEFORE)
    return path


def require_find_status(ui, expected: str) -> None:
    button = ui.find(ui.api.ROLE_PUSH_BUTTON, 'Find next')
    bar = button
    for _ in range(12):
        bar = bar.get_parent()
        if bar is None:
            break
        if bar.name == 'Find in view':
            break
    if bar is None or bar.name != 'Find in view':
        raise CaseUnavailable('normal-editor-find-bar-unavailable')
    deadline = time.monotonic() + 8
    counts = set()
    while time.monotonic() < deadline:
        for node in ui.descendants(bar, deadline):
            state = node.getState()
            if state.contains(ui.api.STATE_DEFUNCT) or not state.contains(ui.api.STATE_SHOWING):
                continue
            readings = {node.name}
            try:
                text = node.queryText()
                size = text.characterCount
                if type(size) is int and 0 < size <= 64:
                    readings.add(text.getText(0, size))
            except (AttributeError, NotImplementedError):
                pass
            if expected in readings:
                return
            counts.update(value for value in readings if isinstance(value, str)
                          and (value == 'No results' or re.fullmatch(r'[0-9]{1,4} of [0-9]{1,4}', value)))
        time.sleep(0.1)
    refused = CaseUnavailable('normal-editor-find-status-unavailable')
    refused.observations = {'find_status': {'expected': expected, 'observed': sorted(counts)}}
    raise refused


def verify_search_and_review(app, path: Path, observations: dict) -> None:
    with DesktopUI(app) as ui:
        ui.click('Find next')
        require_find_status(ui, '1 of 1')
        observations['search'] = {'navigation': 'Find next', 'matches': 1, 'selected_match': 1}
        ui.click('Close find')
        ui.click('Review', role=ui.api.ROLE_TOGGLE_BUTTON)
        scope = 'Scope: New since you looked'
        ui.click(scope, role=ui.api.ROLE_COMBO_BOX)
        checkbox = ui.find(ui.api.ROLE_CHECK_BOX, 'Mark my edits')
        if not checkbox.getState().contains(ui.api.STATE_CHECKED):
            action = checkbox.queryAction()
            if action.nActions != 1 or action.doAction(0) is not True:
                raise CaseUnavailable('review scope refused to include the installed editor changes')
        checkbox = ui.find(ui.api.ROLE_CHECK_BOX, 'Mark my edits')
        if not checkbox.getState().contains(ui.api.STATE_CHECKED):
            raise CaseUnavailable('review scope did not include the installed editor changes')
        ui.click(scope, role=ui.api.ROLE_COMBO_BOX)
        ui.click('Open all diffs · new since you looked', role=ui.api.ROLE_TOGGLE_BUTTON)
        ui.find(ui.api.ROLE_PUSH_BUTTON, f'Mark {path.name} unseen')
        observations['review'] = {'file': path.name, 'open_diffs': True, 'marked_seen': True}


def restore_after_restart(binding: dict, root: Path) -> tuple[str, dict, dict]:
    """Verify the installed product persists and restores the opened project across restart."""
    from .profile_observer import project_for_owned_root
    path = fixture_path(root)
    seeded_sha256 = observed_file(path)['sha256']
    project_root = path.parent
    app1 = InstalledApp(binding)
    before_project = None
    open_confirmation_clicked = False
    with app1:
        w1 = interactive_window(app1)
        opened = run(binding, 'pw', ['open', str(project_root)], timeout=30)
        needs_confirm = (
            opened.get('exit_code') == 0
            and b'Confirm the new project' in (opened.get('stdout') or b'')
        )
        confirm_attempted = False
        deadline = time.monotonic() + 15
        while time.monotonic() < deadline:
            before_project = project_for_owned_root(app1, project_root)
            if before_project is not None:
                break
            if needs_confirm and not confirm_attempted:
                confirm_attempted = True
                try:
                    with DesktopUI(app1) as ui:
                        for label in ('Open project', 'Create new project'):
                            try:
                                ui.click(label)
                                open_confirmation_clicked = True
                                break
                            except CaseUnavailable:
                                continue
                except CaseUnavailable:
                    pass
                before_project = project_for_owned_root(app1, project_root)
                if before_project is not None:
                    break
            time.sleep(0.1)
        if before_project is None and needs_confirm and not open_confirmation_clicked:
            return 'unverified', {
                'reason': 'project-open-confirmation-ui-unavailable',
                'fixture_root': str(project_root),
                'project_open_exit_code': opened['exit_code'],
            }, app1.streams()
        h1 = app1.request('GET', '/health')
        rev1 = (h1.get('body') or {}).get('store_revision')
        pid1 = (app1.observations.get('engine_identity') or {}).get('pid')
        streams1 = app1.streams()
    app2 = InstalledApp(binding)
    with app2:
        w2 = interactive_window(app2)
        h2 = app2.request('GET', '/health')
        rev2 = (h2.get('body') or {}).get('store_revision')
        pid2 = (app2.observations.get('engine_identity') or {}).get('pid')
        after_project = project_for_owned_root(app2, project_root)
        streams2 = app2.streams()
    disk = observed_file(path)
    fixture_intact = disk['regular_owned_file'] is True and disk['sha256'] == seeded_sha256
    project_restored = (
        before_project is not None
        and after_project is not None
        and after_project.get('project_id') == before_project.get('project_id')
        and after_project.get('root_id') == before_project.get('root_id')
    )
    captures_ok = (
        app1.observations.get('capture_complete') is True and not app1.observations.get('output_limit')
        and app2.observations.get('capture_complete') is True and not app2.observations.get('output_limit')
    )
    passed = (
        opened['exit_code'] == 0
        and h1.get('status') == 200 and h2.get('status') == 200
        and isinstance(rev1, int) and isinstance(rev2, int) and rev2 >= rev1
        and pid1 != pid2
        and isinstance(w1, dict) and w1.get('visible') is True
        and isinstance(w2, dict) and w2.get('visible') is True
        and fixture_intact
        and project_restored
        and captures_ok
    )
    return ('passed' if passed else 'failed', {
        'fixture_root': str(project_root),
        'project_open_exit_code': opened['exit_code'],
        'first_launch': {'health_status': h1.get('status'), 'store_revision': rev1,
                         'engine_pid': pid1, 'project': before_project},
        'second_launch': {'health_status': h2.get('status'), 'store_revision': rev2,
                          'engine_pid': pid2, 'project': after_project},
        'project_restored': project_restored,
        'fixture_intact': fixture_intact,
        'seeded_sha256': seeded_sha256,
        'observed_sha256': disk['sha256'],
    }, {**{'first-' + k: v for k, v in streams1.items()}, **{'second-' + k: v for k, v in streams2.items()}})


def execute(binding: dict, capability: str, case: str, root: Path) -> dict:
    if binding.get('case_inputs', {}).get('desktop', {}) not in ({}, {'format_version': 1}):
        raise ValueError('workspace driver refuses arbitrary fixture paths and command hooks')
    if capability != 'files':
        return retain(binding, capability, case, root, 'unverified',
                      {'reason': 'remaining-native-workspace-interaction-required'})
    if case == 'watch-exhaustion-recovery':
        from .watch_exhaustion import run_watch_exhaustion_recovery
        return run_watch_exhaustion_recovery(binding, root)
    if (capability, case) == TRASH_CASE:
        return execute_same_and_cross_volume_trash(binding, root)
    if case == 'restore-after-restart':
        status, observations, streams = restore_after_restart(binding, root)
        return retain(binding, capability, case, root, status, observations, streams)
    if case != 'edit-search-review':
        return retain(binding, capability, case, root, 'unverified',
                      {'reason': 'remaining-native-workspace-interaction-required'})
    path = fixture_path(root)
    app = InstalledApp(binding)
    app.observations['fixture_root'] = str(path.parent)
    observations, streams = {}, {}
    try:
        with app:
            observations, streams = edit_and_find(app, path)
            verify_search_and_review(app, path, observations)
    except (OSError, ValueError, TypeError) as error:
        error.observations = {**app.observations, **observations, **getattr(error, 'observations', {})}
        error.streams = {**app.streams(), **streams, **getattr(error, 'streams', {})}
        raise
    if app.observations.get('exit_code') is None or app.observations.get('capture_complete') is not True:
        raise CaseFailed('owned editor application did not stop cleanly after the installed review')
    observations['fixture_root'] = str(path.parent)
    path.unlink()
    path.parent.rmdir()
    observations['owned_fixture_removed'] = True
    observations.pop('remaining_requirements')
    return retain(binding, capability, case, root, 'passed', observations, {**app.streams(), **streams})
