"""The shared parallel index, search and scan workload, driven through the installed app's AT-SPI tree."""
from __future__ import annotations

from datetime import datetime
from pathlib import Path
import shlex
import tempfile
import time

from . import parallel_workload
from .app import InstalledApp
from .desktop_ui import DesktopUI, interactive_window, retry_inventory
from .process import run
from .profile_observer import project_for_owned_root
from .records import CaseFailed, CaseUnavailable
from .ui_adapter import dismiss_first_run_gate

MAX_NODES = 4096


def _children(node, count: int) -> list:
    """Children in reading order for a stack; one removed while the page re-renders is skipped until the next poll."""
    children = []
    for index in reversed(range(max(0, min(count, 1024)))):
        try:
            children.append(node[index])
        except IndexError:
            continue
    return children


class AtspiSurface:
    """Workload actions on the owned installed window, observed as an assistive client sees it."""

    def __init__(self, ui: DesktopUI):
        self.ui = ui

    def press(self, name: str) -> None:
        deadline = time.monotonic() + parallel_workload.STEP_SECONDS
        while True:
            try:
                self.ui.click(name)
                return
            except CaseUnavailable:
                if time.monotonic() > deadline:
                    raise

    def fill_search(self, text: str) -> None:
        # The query field is an editable combo box that refuses AT-SPI text replacement. The query is pasted:
        # typing a filter value one key at a time splits it at the filter boundary ("kind:f ile").
        try:
            self.ui.fill(self.ui.api.ROLE_COMBO_BOX, 'Search query', text, prefer_keyboard=True, paste=True)
        except CaseUnavailable as error:
            focused = [[str(node.getRoleName()), (node.name or '').strip()]
                       for _, window in self.ui.windows() for node in self._showing(window)
                       if node.getState().contains(self.ui.api.STATE_FOCUSED)]
            error.observations = {**getattr(error, 'observations', {}), 'focused': focused}
            raise

    def _showing(self, root):
        pending, seen = [root], 0
        while pending:
            node = pending.pop()
            seen += 1
            if node is None or seen > MAX_NODES:
                return
            # WebKitGTK leaves some wrapper nodes without SHOWING above showing content, so traversal never prunes.
            try:
                showing = node.getState().contains(self.ui.api.STATE_SHOWING)
                count = node.childCount
            except Exception as error:
                if retry_inventory(self.ui.app, error):
                    continue
                raise
            if showing:
                yield node
            pending.extend(_children(node, count))

    def _label(self, node, with_text: bool) -> str:
        name = (node.name or '').strip()
        if name or not with_text:
            return name
        try:
            text = node.queryText()
            return str(text.getText(0, min(int(text.characterCount), 256))).strip()
        except Exception:
            return ''

    def labels(self) -> list[str]:
        return [label for _, window in self.ui.windows() for node in self._showing(window)
                if (label := self._label(node, False))]

    def outline(self) -> list[list[str]]:
        """Role, name, text and showing state of the owned windows' nodes, kept when a step never showed."""
        rows = []
        for _, window in self.ui.windows():
            pending = [window]
            while pending and len(rows) < parallel_workload.OUTLINE_ROWS:
                node = pending.pop()
                if node is None:
                    continue
                try:
                    showing = node.getState().contains(self.ui.api.STATE_SHOWING)
                    rows.append([str(node.getRoleName()), (node.name or '').strip(), self._label(node, True)[:80],
                                 'showing' if showing else 'hidden'])
                    pending.extend(_children(node, node.childCount))
                except Exception as error:
                    if not retry_inventory(self.ui.app, error):
                        raise
        return rows

    def labels_within(self, name: str) -> list[str]:
        for _, window in self.ui.windows():
            for node in self._showing(window):
                if (node.name or '').strip() == name:
                    return [label for child in self._showing(node) if child is not node
                            and (label := self._label(child, True))]
        return []


def parallel_samples_gui(binding: dict) -> dict:
    """Open a 2,000-file project in the installed app and run the shared workload through its UI."""
    app = InstalledApp(binding)
    with tempfile.TemporaryDirectory(prefix='pw-perf-parallel-gui-') as directory:
        fixture = Path(directory).resolve() / 'fixture'
        digest = parallel_workload.write_fixture(fixture)
        try:
            with app:
                window = interactive_window(app)
                with DesktopUI(app) as ui:
                    onboarding = dismiss_first_run_gate(ui)
                opened = run(app.binding, 'pw', ['open', str(fixture)], timeout=60)
                if opened['exit_code'] or opened['timed_out'] or opened['output_limit']:
                    raise CaseFailed('installed CLI refused the parallel workload project')
                deadline = time.monotonic() + 30
                while project_for_owned_root(app, fixture) is None:
                    if time.monotonic() > deadline:
                        raise CaseUnavailable('installed GUI did not register the parallel workload project')
                    time.sleep(0.1)
                with DesktopUI(app) as ui:
                    started_wall = time.time()
                    result = parallel_workload.measure(AtspiSurface(ui))
        finally:
            app.stop()
    walks = engine_root_walks(Path.home() / '.config/paintedwolf', fixture, started_wall)
    return {**result, 'summary': parallel_workload.summary(result), 'fixture_sha256': digest,
            'engine_root_walks': walks, 'interactive_window': window, 'onboarding': onboarding,
            'app': app.observations}


def engine_root_walks(config: Path, root: Path, started_wall: float) -> list[dict]:
    """The engine's completed walks of the fixture root, in ms from the workload start, from its log."""
    walks = []
    for name in ('engine.log.1', 'engine.log'):
        try:
            lines = (config / name).read_text(errors='replace').splitlines()
        except OSError:
            continue
        for line in lines:
            if 'msg="source catalog root walked"' not in line:
                continue
            try:
                fields = dict(token.split('=', 1) for token in shlex.split(line) if '=' in token)
                at = datetime.fromisoformat(fields['time']).timestamp()
            except (ValueError, KeyError):
                continue
            if fields.get('root') != str(root):
                continue
            walks.append({'completed_ms': round((at - started_wall) * 1000, 1),
                          'duration_ms': int(fields['duration_ms']) if fields.get('duration_ms', '').isdigit() else None,
                          'entries': int(fields['entries']) if fields.get('entries', '').isdigit() else None})
    return walks
