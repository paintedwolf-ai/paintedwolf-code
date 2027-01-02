"""The shared parallel index, search and scan workload, driven through the installed app's AT-SPI tree."""
from __future__ import annotations

from pathlib import Path
import tempfile
import time

from . import analogs, workload
from .. import engine_work
from ..app import InstalledApp
from ..desktop_ui import DesktopUI, interactive_window, retry_inventory
from ..process import run
from ..profile_observer import project_for_owned_root, scan_ledger
from ..records import CaseFailed, CaseUnavailable
from ..ui_adapter import dismiss_first_run_gate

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
        deadline = time.monotonic() + workload.STEP_SECONDS
        while True:
            try:
                self.ui.click(name)
                return
            except CaseUnavailable:
                if time.monotonic() > deadline:
                    raise

    def fill_search(self, text: str) -> None:
        # The query field is an editable combo box that refuses AT-SPI text replacement. The query is pasted
        # as one input: typing issues as-you-type queries, and the search analog counts one query per entry.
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
            while pending and len(rows) < workload.OUTLINE_ROWS:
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

    def _container(self, name: str):
        for _, window in self.ui.windows():
            for node in self._showing(window):
                if (node.name or '').strip() == name:
                    return node
        return None

    def labels_within(self, name: str) -> list[str]:
        container = self._container(name)
        if container is None:
            return []
        return [label for child in self._showing(container) if child is not container
                and (label := self._label(child, True))]

    def identities(self, name: str, match) -> set | None:
        """Accessible object paths under a container whose label matches; None when a path is unknown."""
        container = self._container(name)
        if container is None:
            return set()
        found = set()
        for child in self._showing(container):
            if child is container or not match(self._label(child, True)):
                continue
            path = getattr(child, 'path', None)
            if not isinstance(path, str) or not path:
                return None
            found.add(path)
        return found

    def rows_within(self, name: str) -> int | None:
        container = self._container(name)
        if container is None:
            return None
        return sum(1 for child in self._showing(container) if str(child.getRoleName()) == 'list item')

    def items_within(self, name: str) -> list[list[str]]:
        container = self._container(name)
        if container is None:
            return []
        items: list[list[str]] = []
        for child in self._showing(container):
            if str(child.getRoleName()) != 'list item':
                continue
            item_labels = [label for node in self._showing(child) if (label := self._label(node, True))]
            if item_labels:
                items.append(item_labels)
        return items


def parallel_samples_gui(binding: dict) -> dict:
    """Open a 2,000-file project in the installed app and run the shared workload through its UI."""
    app = InstalledApp(binding)
    snapshot_settings = engine_work.enable_snapshot()
    work = None
    with tempfile.TemporaryDirectory(prefix='pw-perf-parallel-gui-') as directory:
        fixture = Path(directory).resolve() / 'fixture'
        digest = workload.write_fixture(fixture)
        try:
            with app:
                window = interactive_window(app)
                with DesktopUI(app) as ui:
                    onboarding = dismiss_first_run_gate(ui)
                try:
                    opened_work, work = engine_work.quiescent_read(), engine_work.quiescent_read
                except CaseUnavailable as error:
                    unread = str(error)
                opened = run(app.binding, 'pw', ['open', str(fixture)], timeout=60)
                if opened['exit_code'] or opened['timed_out'] or opened['output_limit']:
                    raise CaseFailed('installed CLI refused the parallel workload project')
                deadline = time.monotonic() + 30
                while project_for_owned_root(app, fixture) is None:
                    if time.monotonic() > deadline:
                        raise CaseUnavailable('installed GUI did not register the parallel workload project')
                    time.sleep(0.1)
                with DesktopUI(app) as ui:
                    result = workload.measure(AtspiSurface(ui), work=work)
                if not result['errors']:
                    result['scan_ledger'] = scan_ledger(app, fixture)
                    result['index_stores'] = analogs.index_stores(Path.home() / '.config/paintedwolf')
                    if work is not None:
                        result['engine_work'] = analogs.engine_work(
                            opened_work, work(), result.pop('search_snapshots'), result.pop('search_opening_snapshots'),
                            project_for_owned_root(app, fixture)['root_id'])
                    else:
                        result['engine_work_unread'] = unread
        finally:
            app.stop()
            engine_work.disable_snapshot(snapshot_settings)
    return {**result, 'summary': workload.summary(result), 'fixture_sha256': digest,
            'interactive_window': window, 'onboarding': onboarding, 'app': app.observations}
