"""Compare the installed Updates panel with the signed native package candidate."""
import json
import subprocess
import time

from .app import InstalledApp
from .desktop_ui import DesktopUI, retry_inventory
from .records import CaseFailed, CaseUnavailable
from .ui_adapter import dismiss_first_run_gate

APT_CANDIDATE = """
import apt, json
cache = apt.Cache()
pkg = cache['painted-wolf-code']
installed, candidate = pkg.installed, pkg.candidate
if not installed or not candidate:
    print('null')
else:
    print(json.dumps({'name': pkg.name, 'installed': installed.version, 'version': candidate.version,
        'architecture': candidate.architecture, 'sha256': candidate.record.get('SHA256'),
        'origins': [[o.origin, o.archive, o.trusted] for o in candidate.origins if o.archive != 'now']}))
"""


def apt_candidate(binding, channel):
    result = subprocess.run(['/usr/bin/python3', '-I', '-c', APT_CANDIDATE], capture_output=True,
                            env={'LC_ALL': 'C', 'PATH': '/usr/bin:/bin'}, timeout=30)
    if result.returncode or len(result.stdout) > 8192:
        raise CaseUnavailable('signed APT candidate observation is unavailable')
    record = json.loads(result.stdout)
    if not record or not record.get('origins'):
        raise CaseUnavailable('installed source case requires a signed repository offering the final DEB')
    if (record['name'] != 'painted-wolf-code' or record['installed'] != record['version']
            or record['architecture'] != binding['artifact']['architecture']
            or record['sha256'] != binding['artifact']['identity']['sha256']
            or record['origins'] != [['Painted Wolf Code', channel, True]]):
        raise CaseFailed('cached APT candidate differs from the exact final package or its trusted preview source')
    return record


def rendered_facts(ui, record, channel):
    version, arch = record['version'], record['architecture']
    expected = {
        'owner': f"Package database owner of the installed executable path: {record['name']}.",
        'database_version': f"Package database version: {version} ({arch}). The running version is shown separately above.",
        'candidate': f"Cached package candidate: {version} ({arch}). It is not newer than the database version.",
        'repository': f"Source: Painted Wolf Code; suite: {channel}. Its release channel is independent of your upstream feed preference.",
    }
    actions, found, ever_showing, related = [], set(), set(), set()
    prefixes = ('Package database ', 'Cached package candidate:', 'Source: ', 'Installed from the ',
                'This copy was not installed', 'Package ownership', 'This installation', 'The package-source ',
                'The selected candidate ', 'Running Nix build', 'No candidate from', 'The package manager returned')
    deadline = time.monotonic() + 55
    controls = {ui.api.ROLE_PUSH_BUTTON, ui.api.ROLE_PAGE_TAB, ui.api.ROLE_TOGGLE_BUTTON}
    while ui.app.process.poll() is None and time.monotonic() < deadline:
        matches = {}
        scroll_target = None
        snapshot_present = set()
        try:
            for _, window in ui.windows(deadline):
                for node in ui.descendants(window, deadline):
                    if not ui.visible(node, require_showing=False):
                        continue
                    name = node.name or ''
                    role = node.getRole()
                    showing = ui.visible(node)
                    if showing and name in ('Settings', 'Updates', 'Check now') and role in controls:
                        matches.setdefault(name, []).append(node)
                    if 'Check now' not in actions:
                        continue
                    labels = {name}
                    if role in (ui.api.ROLE_PARAGRAPH, ui.api.ROLE_TEXT, ui.api.ROLE_STATIC):
                        try:
                            text = node.queryText()
                            if 0 < text.characterCount <= 512:
                                labels.add(text.getText(0, text.characterCount))
                        except NotImplementedError:
                            pass
                    if showing:
                        related.update(value[:210] for value in labels
                                       if len(related) < 12 and value.startswith(prefixes))
                    for field, label in expected.items():
                        if label in labels:
                            snapshot_present.add(field)
                            if showing:
                                ever_showing.add(field)
                            elif field not in ever_showing and scroll_target is None:
                                scroll_target = node
        except CaseUnavailable:
            if time.monotonic() < deadline:
                raise
            break
        except Exception as error:
            if not retry_inventory(ui.app, error):
                raise
            continue
        found = snapshot_present & ever_showing
        if snapshot_present == set(expected) and ever_showing == set(expected) and 'Check now' in actions:
            return {'visible': expected, 'navigation': actions}
        if scroll_target is not None:
            scroll_target.queryComponent().scrollTo(ui.api.SCROLL_ANYWHERE)
        if 'Check now' not in actions:
            next_action = next((name for name in ('Check now', 'Updates', 'Settings')
                                if name not in actions and name in matches), None)
            if next_action:
                nodes = matches[next_action]
                if len(nodes) != 1:
                    raise CaseUnavailable('installed Updates control is ambiguous: ' + next_action)
                action = nodes[0].queryAction()
                if action.nActions != 1 or action.doAction(0) is not True:
                    raise CaseUnavailable('installed Updates control refused action: ' + next_action)
                actions.append(next_action)
        time.sleep(.12)
    raise CaseFailed('installed Updates panel did not show ' + ', '.join(sorted(set(expected) - found))
                     + ' after ' + ', '.join(actions) + '; visible package text: ' + json.dumps(sorted(related)))


def observe(binding, channel):
    if binding['artifact']['installation'] != 'deb':
        raise CaseUnavailable('installed source panel needs a verified native repository candidate for this package family')
    record = apt_candidate(binding, channel)
    with InstalledApp(binding) as app:
        with DesktopUI(app) as ui:
            dismiss_first_run_gate(ui)
            panel = rendered_facts(ui, record, channel)
        if app.request('GET', '/health')['status'] != 200:
            raise CaseFailed('installed app became unhealthy during package source check')
    if not app.observations.get('capture_complete') or app.observations.get('output_limit'):
        raise CaseFailed('installed package source panel capture was incomplete')
    return {'package_candidate': record, 'updates_panel': panel, 'healthy_after_check': True}
