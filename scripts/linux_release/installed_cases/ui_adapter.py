"""Ordinary installed AT-SPI UI adapter for native-token-bound GUI cases.

Keeps the product credential boundary 100% intact: never writes api.token to
disk and never invokes private /v1/* HTTP routes when private_api_available is
False. All user actions flow through ordinary labeled AT-SPI controls and
read-only profile_observer witnesses.
"""
from __future__ import annotations

from pathlib import Path
import time
import uuid

from .desktop_ui import DesktopUI, retry_inventory
from .process import run
from .provider import GUI_API_KEY, MODEL
from .profile_observer import (
    default_model_policy,
    invocations,
    project_for_owned_root,
    provider_for_endpoint,
    sessions_for_project,
)
from .records import CaseFailed, CaseUnavailable

ONBOARDING_MODEL_DISMISS = ('Continue without a local model', 'Continue without configuring a model')
ONBOARDING_STEPS = ('Continue', 'Get started')
SETTLED_SHELL_BUTTONS = frozenset({'Settings', 'Add AI provider', 'AI providers', 'All projects', 'Open a folder…', 'Files'})
PROVIDER_NAME_FIELDS = ('Name (optional)', 'Name (optional) e.g. GPU box, Work account')
PROVIDER_URL_FIELDS = ('Endpoint URL', 'Endpoint URL http://127.0.0.1:8080/v1')


PROVIDER_ROUTE_CONTROLS = ('AI providers', 'Rename display name', 'Add AI provider')


def _visible_controls(ui: DesktopUI, deadline: float, *, provider_route=False) -> tuple[dict[str, object], dict[str, object]]:
    """Collect visible push buttons and radio buttons in one bounded AT-SPI pass."""
    buttons: dict[str, object] = {}
    radios: dict[str, object] = {}
    route = {name: [] for name in PROVIDER_ROUTE_CONTROLS}
    push_role = ui.api.ROLE_PUSH_BUTTON
    radio_role = getattr(ui.api, 'ROLE_RADIO_BUTTON', None)
    try:
        for _, window in ui.windows(deadline):
            for node in ui.descendants(window, deadline):
                try:
                    if not ui.visible(node):
                        continue
                    role = node.getRole()
                    name = (node.name or '').strip()
                    if not name:
                        continue
                    if role == push_role and provider_route and name in route:
                        route[name].append((window, node))
                    if role == push_role and name not in buttons:
                        buttons[name] = node
                    elif radio_role is not None and role == radio_role and name not in radios:
                        radios[name] = node
                except Exception as error:
                    if retry_inventory(ui.app, error):
                        if provider_route:
                            return _refuse_provider_view(ui, 'inventory-retry')
                        continue
                    raise
    except CaseUnavailable:
        if provider_route:
            return _refuse_provider_view(ui, 'inventory-incomplete')
    except Exception as error:
        if not retry_inventory(ui.app, error):
            raise
        if provider_route:
            return _refuse_provider_view(ui, 'inventory-retry')
    if provider_route:
        resolved = _provider_route_controls(ui, route)
        if isinstance(resolved, str):
            return _refuse_provider_view(ui, resolved)
        for name in PROVIDER_ROUTE_CONTROLS:
            buttons.pop(name, None)
        buttons.update(resolved)
    return buttons, radios


def _refuse_provider_view(ui, reason: str) -> tuple[dict, dict]:
    observations = getattr(ui.app, 'observations', None)
    if isinstance(observations, dict):
        refusals = observations.setdefault('provider_route_refusals', [])
        if len(refusals) < 16 and (not refusals or refusals[-1] != reason):
            refusals.append(reason)
    return {}, {}


def _provider_route_controls(ui, found: dict[str, list]) -> dict[str, object] | str:
    """Resolve the provider list or one provider detail view from a complete inventory.

    The Settings fold keeps its AI providers section link while a provider
    detail replaces Add AI provider with a Back control of the same label.
    The Back control shares the detail panel with Rename display name.
    """
    sections, renames, adds = (found[name] for name in PROVIDER_ROUTE_CONTROLS)
    if len(renames) > 1 or len(adds) > 1:
        return 'ambiguous-provider-navigation-control'
    if not renames:
        if len(sections) > 1:
            return 'ambiguous-provider-navigation-control'
        return {name: rows[0][1] for name, rows in found.items() if rows}
    if adds:
        return 'provider-list-and-detail-together'
    window, rename = renames[0]
    if not sections or len(sections) > 2 or any(owner is not window for owner, _ in sections):
        return 'provider-detail-back-not-in-window'
    back = sections[0][1]
    if len(sections) == 2:
        depths = [_shared_depth(ui, node, rename) for _, node in sections]
        if None in depths or depths[0] == depths[1]:
            return 'ambiguous-provider-detail-back'
        back = sections[depths.index(max(depths))][1]
    return {'AI providers': back, 'Rename display name': rename}


def _ancestry(node, limit: int = 64) -> list | None:
    chain = []
    while node is not None:
        if len(chain) == limit:
            return None
        chain.append(node)
        node = node.parent
    return chain[::-1]


def _shared_depth(ui, left, right) -> int | None:
    """Count accessible ancestors shared by two nodes, from the root."""
    paths = _ancestry(left), _ancestry(right)
    if None in paths:
        return None
    depth = 0
    for a, b in zip(*paths):
        if not ui._same_accessible(a, b):
            break
        depth += 1
    return depth


def _activate_control(node) -> bool:
    try:
        action = node.queryAction()
        return action.nActions >= 1 and action.doAction(0) is True
    except Exception:
        return False


def _fill_first(
    ui,
    labels: tuple[str, ...],
    value: str,
    *,
    require_showing: bool = True,
    dialog_name: str | None = None,
    allow_keyboard_fallback: bool = False,
    prefer_keyboard: bool = False,
) -> str:
    attempts: list[dict] = []
    fill_kwargs: dict = {}
    if not require_showing:
        fill_kwargs['require_showing'] = False
    if dialog_name is not None:
        fill_kwargs['dialog_name'] = dialog_name
    if allow_keyboard_fallback:
        fill_kwargs['allow_keyboard_fallback'] = True
    if prefer_keyboard:
        fill_kwargs['prefer_keyboard'] = True
    if len(labels) > 1 and isinstance(DesktopUI, type) and isinstance(ui, DesktopUI):
        selected = ui.find(ui.api.ROLE_ENTRY, labels, require_showing=require_showing, dialog_name=dialog_name)
        labels = (selected.name,)
    for name in labels:
        try:
            if fill_kwargs:
                ui.fill(ui.api.ROLE_ENTRY, name, value, **fill_kwargs)
            else:
                ui.fill(ui.api.ROLE_ENTRY, name, value)
            return name
        except CaseUnavailable as error:
            attempts.append({
                'label': name,
                'reason': str(error),
                'observations': dict(getattr(error, 'observations', {}) or {}),
            })
            continue
    err = CaseUnavailable(f'installed UI entry unavailable: {labels[0]}')
    err.observations = {
        'reason': str(err),
        'entry_attempts': attempts,
        **({'dialog_name': dialog_name} if dialog_name is not None else {}),
    }
    raise err


def dismiss_first_run_gate(ui, timeout: float = 25.0) -> list[str]:
    """Dismiss optional first-run onboarding through ordinary AT-SPI button clicks."""
    if not isinstance(ui, DesktopUI):
        try:
            ui.click('Skip')
            return ['Skip']
        except CaseUnavailable:
            pass
        actions: list[str] = []
        for label in ONBOARDING_MODEL_DISMISS:
            try:
                ui.click(label)
                actions.append(label)
                break
            except CaseUnavailable:
                continue
        for label in ONBOARDING_STEPS:
            try:
                ui.click(label)
                actions.append(label)
            except CaseUnavailable:
                continue
        return actions

    actions: list[str] = []
    deadline = time.monotonic() + timeout
    last_clicked: tuple[str, float] | None = None
    radio_selected = False
    while ui.app.process.poll() is None and time.monotonic() < deadline:
        now = time.monotonic()
        scan_deadline = min(deadline, now + 5.0)
        buttons, radios = _visible_controls(ui, scan_deadline)
        if any(label in buttons for label in SETTLED_SHELL_BUTTONS):
            return actions
        target_label = None
        target_node = None
        for label in ('Skip', *ONBOARDING_MODEL_DISMISS, *ONBOARDING_STEPS):
            if label in buttons:
                target_label, target_node = label, buttons[label]
                break
        if target_node is None and not radio_selected:
            for rname, rnode in radios.items():
                if 'Files and chat' in rname:
                    target_label, target_node = 'Files and chat', rnode
                    radio_selected = True
                    break
        if target_node is not None and target_label is not None:
            if last_clicked is None or last_clicked[0] != target_label or (now - last_clicked[1]) >= 1.0:
                if _activate_control(target_node):
                    actions.append(target_label)
                    last_clicked = (target_label, time.monotonic())
                    time.sleep(0.3)
                    continue
        time.sleep(0.15)
    return actions


def _settings_section_control(ui, label: str):
    """Find a Settings section link in the expanded fold, whether or not it reports showing.

    WebKitGTK mounts the fold's links hidden and never sets STATE_SHOWING on them
    after the fold opens; they keep STATE_VISIBLE and accept their action.
    """
    try:
        return ui.find(ui.api.ROLE_PUSH_BUTTON, label, require_showing=False)
    except CaseUnavailable:
        return None


def open_ai_providers_settings(ui, timeout: float = 25.0) -> list[str]:
    """Navigate to AI providers if Add AI provider is not already visible."""
    if not isinstance(ui, DesktopUI):
        nav: list[str] = []
        try:
            ui.find(ui.api.ROLE_PUSH_BUTTON, 'Add AI provider')
            return nav
        except CaseUnavailable:
            pass
        try:
            ui.click('Add a provider')
            return ['Add a provider']
        except CaseUnavailable:
            pass
        for label in ('Settings', 'AI providers'):
            try:
                ui.click(label)
                nav.append(label)
            except CaseUnavailable:
                continue
        return nav

    nav: list[str] = []
    deadline = time.monotonic() + timeout
    expanded = getattr(ui.api, 'STATE_EXPANDED', None)
    forward = ('AI providers', 'Add a provider', 'Settings')
    previous = section_action = None
    detail_closed = False
    route = []
    ui.app.observations['provider_route_states'] = route

    while ui.app.process.poll() is None and time.monotonic() < deadline:
        buttons, _ = _visible_controls(ui, min(deadline, time.monotonic() + 5.0), provider_route=True)
        node = buttons.get('Settings')
        try:
            if node is not None:
                facts = {'expanded': expanded is not None and node.getState().contains(expanded),
                         'previous': previous is not None,
                         'same_accessible': previous is not None and ui._same_accessible(previous, node),
                         'previous_defunct': previous is not None and previous.getState().contains(ui.api.STATE_DEFUNCT),
                         'controls': sorted(set(buttons) & (SETTLED_SHELL_BUTTONS | {'Add a provider', 'Layout', 'General', 'Debug', 'Close settings', 'Get started', 'Continue'}))}
                ancestor = node
                facts['dialog_ancestor'] = False
                for _ in range(24):
                    if ancestor is None:break
                    if ancestor.getRole() == ui.api.ROLE_DIALOG:
                        facts['dialog_ancestor'] = True
                        break
                    ancestor = ancestor.parent
                if not facts['dialog_ancestor'] and previous is not None and facts['previous_defunct'] and not facts['same_accessible'] and not facts['expanded'] and 'Settings' not in forward and 'AI providers' in forward:
                    forward = ('AI providers', 'Add a provider', 'Settings')
                if (facts['expanded'] and not facts['dialog_ancestor'] and 'AI providers' in forward
                        and 'AI providers' not in buttons):
                    section = _settings_section_control(ui, 'AI providers')
                    facts['section_in_fold'] = section is not None
                    if section is not None:
                        buttons = {**buttons, 'AI providers': section}
                if len(route)<10 and (not route or route[-1]!=facts):
                    route.append(facts)
        except Exception as error:
            if retry_inventory(ui.app, error):
                continue
            raise
        if 'Add AI provider' in buttons:
            return nav
        # Selecting a provider replaces Add with a Back button bearing
        # the same label as the Settings section. Only act on a distinct
        # detail control once, then wait for the provider list.
        if 'Rename display name' in buttons:
            back = buttons.get('AI providers')
            if (not detail_closed and back is not None
                    and (section_action is None or not ui._same_accessible(back, section_action))):
                if not _activate_control(back):
                    raise CaseUnavailable('provider-detail-back-refused')
                detail_closed = True
                nav.append('AI providers')
                forward = ()
        for label in (() if 'Rename display name' in buttons else forward):
            node = buttons.get(label)
            if node is None:
                continue
            if label == 'Settings' and expanded is not None and node.getState().contains(expanded):
                continue
            # The Settings action toggles a fold. Wait for an accepted transition to render.
            if label == 'Settings' and facts['dialog_ancestor']:
                continue
            if _activate_control(node):
                if label == 'Settings':
                    previous = node
                if label == 'AI providers':
                    section_action = node
                nav.append(label)
                forward = forward[:forward.index(label)]
                break
        time.sleep(0.15)
    error = CaseUnavailable('provider-list-not-observed')
    error.navigation = nav
    raise error


def _open_provider_form(ui) -> list[str]:
    onboarding = dismiss_first_run_gate(ui)
    navigation = []
    try:
        navigation = open_ai_providers_settings(ui)
        ui.click('Add AI provider')
    except CaseUnavailable as error:
        if isinstance(DesktopUI, type) and isinstance(ui, DesktopUI):
            buttons, _ = _visible_controls(ui, time.monotonic() + 3.0)
            observations = dict(getattr(error, 'observations', {}))
            observations['desktop_control'] = {
                **observations.get('desktop_control', {}),
                'onboarding_actions': onboarding[-8:],
                'settings_navigation': getattr(error, 'navigation', navigation),
                'visible_route_controls': sorted(buttons.keys() & (SETTLED_SHELL_BUTTONS | {'Add a provider'})),
                'route_states': ui.app.observations.get('provider_route_states', []),
                'route_refusals': ui.app.observations.get('provider_route_refusals', []),
            }
            error.observations = observations
        raise
    return [*onboarding, *navigation]


def add_keyless_provider_via_ui(app, fixture) -> tuple[str, dict, list[str]]:
    """Add a keyless OpenAI-compatible provider via AT-SPI and verify via profile_observer."""
    label = 'Installed UI ' + uuid.uuid4().hex
    with DesktopUI(app) as ui:
        route = _open_provider_form(ui)
        ui.click('OpenAI-compatible', require_showing=False, dialog_name='Add an AI provider')
        _fill_first(
            ui,
            PROVIDER_NAME_FIELDS,
            label,
            require_showing=False,
            dialog_name='Add an AI provider',
            allow_keyboard_fallback=True,
            prefer_keyboard=True,
        )
        _fill_first(
            ui,
            PROVIDER_URL_FIELDS,
            fixture.base_url,
            require_showing=False,
            dialog_name='Add an AI provider',
            allow_keyboard_fallback=True,
            prefer_keyboard=True,
        )
        ui.click('Add AI provider', require_showing=False, dialog_name='Add an AI provider')
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        witness = provider_for_endpoint(app, label, fixture.base_url)
        if witness is not None:
            return label, witness, route
        time.sleep(0.1)
    raise ValueError('normal provider form did not persist the selected keyless provider')


def add_litellm_provider_via_ui(app, fixture) -> tuple[str, dict, list[str]]:
    """Add a LiteLLM provider via AT-SPI with GUI_API_KEY so /v1/model/info publishes tool capabilities."""
    fixture.gui_purpose = True
    label = 'Installed UI ' + uuid.uuid4().hex
    with DesktopUI(app) as ui:
        route = _open_provider_form(ui)
        ui.click('LiteLLM', require_showing=False, dialog_name='Add an AI provider')
        _fill_first(
            ui,
            PROVIDER_NAME_FIELDS,
            label,
            require_showing=False,
            dialog_name='Add an AI provider',
            allow_keyboard_fallback=True,
            prefer_keyboard=True,
        )
        _fill_first(
            ui,
            ('Endpoint URL http://localhost:4000/v1', 'Endpoint URL http://127.0.0.1:8080/v1', 'Endpoint URL'),
            fixture.base_url,
            require_showing=False,
            dialog_name='Add an AI provider',
            allow_keyboard_fallback=True,
            prefer_keyboard=True,
        )
        pw_role = getattr(ui.api, 'ROLE_PASSWORD_TEXT', ui.api.ROLE_ENTRY)
        ui.fill(
            pw_role,
            'API key Paste your API key\u2026',
            GUI_API_KEY,
            require_showing=False,
            dialog_name='Add an AI provider',
            allow_keyboard_fallback=True,
            prefer_keyboard=True,
        )
        ui.click('Add AI provider', require_showing=False, dialog_name='Add an AI provider')
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        auth_observed = any(
            isinstance(obs, dict)
            and obs.get('kind') == 'litellm-proxy'
            and obs.get('fixture_credential_observed') is True
            for obs in getattr(fixture, 'discovery_observations', ())
        )
        if not auth_observed:
            time.sleep(0.1)
            continue
        witness = provider_for_endpoint(
            app,
            label,
            fixture.base_url,
            expected_kind='litellm-proxy',
            credential_observed=True,
        )
        if witness is not None and witness.get('requires_api_key') is True and witness.get('credential_present') is True:
            return label, witness, route
        time.sleep(0.1)
    raise ValueError('normal provider form did not persist the selected LiteLLM provider with verified credential')


def select_discovered_model_via_ui(app, label: str, model: str, provider_id: str, timeout: float = 15.0) -> dict:
    """Select a discovered model as the Default model via AT-SPI and verify model-policy.yaml."""
    item_label = f'{label} — {model}'
    with DesktopUI(app) as ui:
        # From the newly added provider detail page, click the breadcrumb 'AI providers' button
        # (last matching visible push button) to return to the overview containing Default model.
        if isinstance(DesktopUI, type) and isinstance(ui, DesktopUI):
            ai_matches = []
            deadline_nav = time.monotonic() + 5.0
            for _, window in ui.windows(deadline_nav):
                for candidate in ui.descendants(window, deadline_nav):
                    try:
                        if (
                            candidate.getRole() == ui.api.ROLE_PUSH_BUTTON
                            and candidate.name == 'AI providers'
                            and ui.visible(candidate, require_showing=False)
                        ):
                            ai_matches.append(candidate)
                    except Exception:
                        continue
            if ai_matches:
                ai_matches[-1].queryAction().doAction(0)
        else:
            try:
                ui.click('AI providers')
            except CaseUnavailable:
                pass
        combo = ui.find(ui.api.ROLE_COMBO_BOX, 'Default model')
        if combo.queryAction().doAction(0) is not True:
            raise ValueError('Default model combo box refused its open action')
        option = ui.find(ui.api.ROLE_TOGGLE_BUTTON, item_label, require_showing=False)
        if option.queryAction().doAction(0) is not True:
            raise ValueError('discovered model option refused its select action')
        try:
            ui.click('Close settings')
        except CaseUnavailable:
            pass
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        policy = default_model_policy(app)
        if policy is not None and policy['provider_id'] == provider_id and policy['model'] == model:
            return {'default_selection_observed': True, 'model_policy': policy, 'via': 'atspi_ui'}
        time.sleep(0.1)
    raise ValueError('selected default model did not persist in model-policy.yaml')


def remove_provider_via_ui(app, label: str) -> bool:
    """Remove a fixture provider through ordinary AT-SPI UI controls if present."""
    with DesktopUI(app) as ui:
        for button in (f'Remove {label}', 'Remove provider', 'Delete provider'):
            try:
                ui.click(button)
                return True
            except CaseUnavailable:
                continue
    return False


def approve_redacted_send_via_ui(app, timeout: float = 30.0) -> dict:
    """Click 'Send redacted' directly or via the 'Other choices' GrantMenu on a pre-send approval card."""
    deadline = time.monotonic() + timeout
    with DesktopUI(app) as ui:
        while time.monotonic() < deadline:
            try:
                ui.click('Send redacted')
                return {'action': 'Send redacted', 'via': 'atspi_ui', 'status': 'approved'}
            except CaseUnavailable:
                pass
            for menu_label in ('Other choices', 'More durations'):
                try:
                    menu_btn = ui.find(ui.api.ROLE_COMBO_BOX, menu_label)
                except CaseUnavailable:
                    continue
                if menu_btn.queryAction().doAction(0) is not True:
                    raise ValueError('approval grant menu refused its open action')
                item = ui.find(ui.api.ROLE_MENU_ITEM, 'Send redacted')
                if item.queryAction().doAction(0) is not True:
                    raise ValueError('Send redacted menu item refused its select action')
                return {'action': 'Send redacted', 'via': 'atspi_ui_grant_menu', 'menu': menu_label, 'status': 'approved'}
            time.sleep(0.1)
    raise CaseUnavailable('installed visual fixture did not expose a Send redacted AT-SPI control')


class GuiToolTurn:
    """Ordinary AT-SPI + pw-open + profile_observer turn adapter for GUI launches without api.token."""

    def __init__(self, app, provider, project: Path, *, vision: bool = False):
        if type(vision) is not bool:
            raise ValueError('installed fixture vision capability must be explicit')
        self.app, self.provider, self.project, self.vision = app, provider, project, vision
        self.workspace = project
        self.provider_label = None
        self.session_id = None
        self._provider_obs_start = 0
        self.observations: dict = {'via': 'atspi_ui_adapter'}

    def _provider_observations_snapshot(self) -> list | None:
        obs = getattr(self.provider, 'observations', None)
        if not isinstance(obs, list):
            return None
        lock = getattr(self.provider, 'lock', None)
        if lock is not None:
            with lock:
                return list(obs)
        return list(obs)

    def _record_provider_obs_start(self) -> None:
        snap = self._provider_observations_snapshot()
        self._provider_obs_start = len(snap) if snap is not None else 0

    def __enter__(self):
        self.provider.gui_purpose = True
        self.provider.supports_vision = self.vision
        self._record_provider_obs_start()
        label, witness, nav = add_litellm_provider_via_ui(self.app, self.provider)
        self.provider_label = label
        sel = select_discovered_model_via_ui(self.app, label, MODEL, witness['provider_id'])
        self.observations.update({'provider_witness': witness, 'navigation': nav, 'model_selection': sel})
        return self.open_project()

    def open_project(self):
        """Open the owned project using the currently selected desktop model."""
        opened = run(self.app.binding, 'pw', ['open', str(self.project)], timeout=30)
        if opened['exit_code'] or opened['timed_out'] or opened['output_limit']:
            raise CaseFailed('installed CLI refused the owned fixture project')
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            proj = project_for_owned_root(self.app, self.project)
            if proj is not None:
                self.observations['project_id'] = proj['project_id']
                sessions = sessions_for_project(self.app, proj['project_id'])
                if sessions:
                    self.session_id = sessions[0]['id']
                    self.observations['session_id'] = self.session_id
                    return self
            time.sleep(0.1)
        raise CaseUnavailable('installed GUI did not establish an observable session for the opened fixture')

    def submit(self):
        self._record_provider_obs_start()
        names = [call.get('name') for call in self.provider.calls]
        task = 'Run the installed qualification fixture using these tools: ' + ', '.join(names) + '.'
        with DesktopUI(self.app) as ui:
            fields = {'What would you like to work on?', 'Message…', 'Message', 'Ask anything', 'Chat input', 'Ask anything…'}
            deadline = time.monotonic() + 25
            while time.monotonic() < deadline:
                available = []
                dismiss = False
                try:
                    for _, window in ui.windows(deadline):
                        for node in ui.descendants(window, deadline):
                            if not ui.visible(node):
                                continue
                            name = node.name
                            if node.getRole() == ui.api.ROLE_PUSH_BUTTON and name == 'Got it':
                                dismiss = True
                            if node.getRole() == ui.api.ROLE_ENTRY and name in fields:
                                available.append(name)
                except Exception as error:
                    if retry_inventory(ui.app, error):
                        continue
                    raise
                if dismiss:
                    ui.click('Got it')
                    continue
                if len(available) == 1:
                    ui.fill(ui.api.ROLE_ENTRY, available[0], task, allow_keyboard_fallback=True, prefer_keyboard=True)
                    break
                time.sleep(0.1)
            else:
                raise CaseUnavailable('installed GUI chat composer entry is unavailable or ambiguous')
            ui.click('Send message')

    def _provider_completed(self) -> bool:
        obs = self._provider_observations_snapshot()
        if obs is None:
            return False
        return any(isinstance(row, dict) and row.get('completed') is True for row in obs[self._provider_obs_start:])

    def wait(self, timeout: float = 90.0) -> list[dict]:
        # A turn may call one tool more than once; the observer reads each tool once.
        names = list(dict.fromkeys(call['name'] for call in self.provider.calls))
        need_result = bool({'page_open', 'capture_page'}.intersection(names))
        deadline = time.monotonic() + timeout
        last_found: list[dict] = []
        while time.monotonic() < deadline:
            found = invocations(self.app, self.session_id, names, include_result=need_result) if need_result else invocations(self.app, self.session_id, names)
            last_found = found
            if found and (not self.vision or self._provider_completed()):
                self.observations['results'] = [
                    {k: row[k] for k in ('message_id', 'tool_call_id', 'tool', 'outcome', 'codes') if k in row}
                    for row in found
                ]
                return found
            time.sleep(0.2)
        error = CaseUnavailable('installed GUI tool result timed out')
        obs = self._provider_observations_snapshot()
        error.observations = {
            'found_count': len(last_found),
            'found_outcomes': [row.get('outcome') for row in last_found[:4]],
            'vision': self.vision,
            'provider_completed': self._provider_completed(),
            'provider_requests': len(obs) if obs is not None else None,
            'provider_images': len(getattr(self.provider, 'images', ())),
            'provider_errors': list(getattr(self.provider, 'errors', ()))[:4],
        }
        raise error

    def __exit__(self, kind, value, traceback):
        if self.provider_label is not None:
            remove_provider_via_ui(self.app, self.provider_label)
            self.provider_label = None
