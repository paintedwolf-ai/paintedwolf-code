"""Parallel indexing, path search and a full scan, driven through the installed desktop UI.

Stdlib only: the Linux installed case drives it through AT-SPI, and the signed macOS
reference drives the same steps through the Accessibility API (`main`, with macos_ax.swift).
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import time
from typing import Callable, Protocol

DIRECTORIES = 40
FILES_PER_DIRECTORY = 50
INDEXED = re.compile(r'^2[,.  ]?000 indexed$')
SEARCH_TARGETS = ((17, 23), (23, 17), (5, 41), (39, 0), (1, 49))
STEP_SECONDS = 120.0
SCAN_SECONDS = 600.0
POLL_SECONDS = 0.1
OUTLINE_ROWS = 1500
# Polls after a settled state is first seen; a remount during them shows as a new accessible object.
SETTLE_POLLS = 3


class Surface(Protocol):
    def press(self, name: str) -> None: ...
    def fill_search(self, text: str) -> None: ...
    def labels(self) -> list[str]: ...
    def labels_within(self, name: str) -> list[str]: ...
    def outline(self) -> list[list[str]]: ...


def write_fixture(root: Path) -> str:
    digest = hashlib.sha256()
    for d in range(DIRECTORIES):
        folder = root / f'module_{d}'
        folder.mkdir(parents=True)
        for f in range(FILES_PER_DIRECTORY):
            body = ''.join(
                f'def function_{d}_{f}_{n}(value):\n    total = value * {n}\n    return eval(str(total))\n\n'
                for n in range(12))
            (folder / f'file_{f}.py').write_text(body)
            digest.update(body.encode())
    return digest.hexdigest()


def measure(surface: Surface, clock: Callable[[], float] = time.monotonic,
            sleep: Callable[[float], None] = time.sleep, work: Callable[[], dict] | None = None) -> dict:
    """Start a full scan, wait for the index count, search five paths, then wait for the scan.

    Index readiness is timed from the start; each search from the query being entered until its
    file renders in the results; the scan from its request until the UI reports it finished.
    `work` reads the engine's work snapshot; each search keeps the pair read around it.
    """
    result: dict = {'search_result_ms': [], 'errors': []}
    if work is not None:
        result['search_snapshots'] = []
    started = clock()

    def until(predicate: Callable[[], bool], seconds: float) -> float | None:
        began = clock()
        while clock() - began < seconds:
            if predicate():
                return clock()
            sleep(POLL_SECONDS)
        return None

    def mounts(name: str, match: Callable[[str], bool]) -> int | None:
        """Distinct accessible objects that carried a settled label; one means it was not remounted.

        Surfaces without object identities (the macOS reference) report None.
        """
        sample = getattr(surface, 'identities', None)
        if sample is None:
            return None
        seen: set = set()
        for _ in range(SETTLE_POLLS):
            current = sample(name, match)
            if current is None:
                return None
            seen |= current
            sleep(POLL_SECONDS)
        return len(seen)

    surface.press('Security scanners')
    surface.press('Run full scan')
    scan_requested = clock()
    surface.press('Files')
    ready = until(lambda: any(INDEXED.match(label) for label in surface.labels_within('Project root details')),
                  STEP_SECONDS)
    if ready is None:
        result['errors'].append('index-count-not-shown')
        result['outline'] = surface.outline()
        return result
    result['index_ready_ms'] = (ready - started) * 1000
    result['index_count_mounts'] = mounts('Project root details', lambda label: bool(INDEXED.match(label)))
    result['search_rows'], result['search_row_mounts'] = [], []
    opening = work() if work is not None else None
    surface.press('Search')
    # The view opens with its own project search; entered queries are counted once it has rendered.
    if until(lambda: bool(surface.labels_within('Search results')), STEP_SECONDS) is None:
        result['errors'].append('search-view-opening-not-shown')
        result['outline'] = surface.outline()
        return result
    if work is not None:
        result['search_opening_snapshots'] = [opening, work()]
    def has_path_part(text: str, part: str) -> bool:
        return re.search(rf'(?:^|[\s/\\]){re.escape(part)}(?:$|[\s/\\])', text) is not None

    def has_any_module(text: str) -> bool:
        return re.search(r'(?:^|[\s/\\])module_\d+(?:$|[\s/\\])', text) is not None

    for directory, file in SEARCH_TARGETS:
        wanted = f'file_{file}.py'
        wanted_dir = f'module_{directory}'
        wanted_path = f'{wanted_dir}/{wanted}'
        before = work() if work is not None else None
        surface.fill_search(f'kind:file {wanted_path}')
        filled = clock()
        matched_row: list[str] = []
        verified_in_row = [False]

        def names_file(label: str, wanted: str = wanted) -> bool:
            return has_path_part(label, wanted)

        def row_matches(wanted: str = wanted, wanted_dir: str = wanted_dir) -> bool:
            items_fn = getattr(surface, 'items_within', None)
            if items_fn is not None:
                items = items_fn('Search results')
                if items:
                    for item_labels in items:
                        name_label = next((lbl for lbl in item_labels if has_path_part(lbl, wanted)), None)
                        if name_label is None:
                            continue
                        dir_labels = [lbl for lbl in item_labels if has_any_module(lbl)]
                        if dir_labels:
                            if any(has_path_part(lbl, wanted_dir) for lbl in dir_labels):
                                matched_row[:] = [name_label]
                                verified_in_row[0] = True
                                return True
                            continue
                        matched_row[:] = [name_label]
                        verified_in_row[0] = False
                        return True
                    return False
            for label in surface.labels_within('Search results'):
                if not has_path_part(label, wanted):
                    continue
                if has_any_module(label):
                    if has_path_part(label, wanted_dir):
                        matched_row[:] = [label]
                        verified_in_row[0] = True
                        return True
                    continue
                matched_row[:] = [label]
                verified_in_row[0] = False
                return True
            return False

        shown = until(row_matches, STEP_SECONDS)
        if shown is None:
            result['errors'].append(f'search-result-not-shown:{wanted_path}')
            result['outline'] = surface.outline()
            return result
        result['search_result_ms'].append((shown - filled) * 1000)
        rows = getattr(surface, 'rows_within', None)
        result['search_rows'].append(rows('Search results') if rows else None)
        result['search_row_mounts'].append(mounts('Search results', names_file))
        if not verified_in_row[0]:
            # Location column is hidden: open the matched row and verify its whole path parts.
            surface.press(matched_row[0])
            opened = until(
                lambda wd=wanted_dir, wf=wanted: any(
                    has_path_part(lbl, wd) and has_path_part(lbl, wf)
                    for lbl in surface.labels() + surface.labels_within('Stage')
                ),
                STEP_SECONDS,
            )
            if opened is None:
                result['errors'].append(f'search-result-path-mismatch:{wanted_path}')
                result['outline'] = surface.outline()
                return result
        if work is not None:
            result['search_snapshots'].append([before, work()])
    surface.press('Security scanners')
    finished = until(lambda: any(scan_finished(label) for label in surface.labels() + surface.labels_within('Stage')),
                     SCAN_SECONDS)
    if finished is None:
        result['errors'].append('full-scan-not-finished')
        result['outline'] = surface.outline()
        return result
    result['scan_complete_ms'] = (finished - scan_requested) * 1000
    return result


def scan_finished(label: str) -> bool:
    """The pass just finished, or it settled into the clean state before the view was observed.

    A pass that finished while the searches ran is timed when first observed, an upper bound.
    """
    return label == 'Full scan finished' or label.startswith('The last full scan finished')


def summary(result: dict) -> dict:
    """The three judged values; a missing value means the step never completed."""
    searches = result.get('search_result_ms') or []
    return {'index_ready_ms': result.get('index_ready_ms'),
            'search_result_ms': max(searches) if len(searches) == len(SEARCH_TARGETS) else None,
            'scan_complete_ms': result.get('scan_complete_ms')}


def until_shown(surface: Surface, label: str, seconds: float = STEP_SECONDS) -> float | None:
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        if label in surface.labels():
            return time.monotonic()
        time.sleep(POLL_SECONDS)
    return None


class MacSurface:
    """Accessibility actions on one owned macOS app process through the compiled macos_ax helper."""

    def __init__(self, helper: Path, pid: int):
        self.helper, self.pid = helper, str(pid)

    def _call(self, *arguments: str) -> str:
        return subprocess.run([str(self.helper), arguments[0], self.pid, *arguments[1:]],
                              capture_output=True, text=True, check=True, timeout=30).stdout

    def press(self, name: str, role: str = 'AXButton') -> None:
        deadline = time.monotonic() + STEP_SECONDS
        while True:
            try:
                self._call('press', role, name)
                return
            except subprocess.CalledProcessError:
                if time.monotonic() > deadline:
                    raise
                time.sleep(POLL_SECONDS)

    def fill_search(self, text: str) -> None:
        self._call('fill', 'AXComboBox', 'Search query', text)

    def labels(self) -> list[str]:
        return [label for _, label in json.loads(self._call('snapshot') or '[]')]

    def labels_within(self, name: str) -> list[str]:
        return json.loads(self._call('within', name) or '[]')

    def outline(self) -> list[list[str]]:
        return json.loads(self._call('snapshot') or '[]')[:OUTLINE_ROWS]


def main() -> None:
    parser = argparse.ArgumentParser(description='Run the workload against a signed macOS app on a scratch profile.')
    parser.add_argument('--app', required=True, type=Path)
    parser.add_argument('--helper', required=True, type=Path)
    parser.add_argument('--output', required=True, type=Path)
    args = parser.parse_args()
    engine = args.app / 'Contents/Helpers/Painted Wolf Code engine.app/Contents/MacOS/pw'
    # A short root keeps the profile's control socket path within the platform limit.
    root = Path(tempfile.mkdtemp(prefix='pwpg-', dir='/tmp')).resolve()
    try:
        profile = root / 'home/.config/paintedwolf'
        profile.mkdir(parents=True)
        environment = {**os.environ, 'HOME': str(root / 'home'), 'LYCAON_CONFIG_DIR': str(profile)}
        fixture_digest = write_fixture(root / 'fixture')
        app = subprocess.Popen([str(args.app / 'Contents/MacOS/painted-wolf-code')], env=environment,
                               stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            surface = MacSurface(args.helper, app.pid)
            surface.press('Files and chat', 'AXRadioButton')
            surface.press('Continue')
            surface.press('Get started')
            if until_shown(surface, 'Open a folder…') is None:
                raise SystemExit('the app shell did not settle')
            opened = subprocess.run([str(engine), 'open', str(root / 'fixture')], env=environment,
                                    capture_output=True, text=True, timeout=60)
            if opened.returncode:
                raise SystemExit(f'pw open failed: {opened.stdout}{opened.stderr}')
            result = measure(surface)
        finally:
            app.terminate()
            app.wait(timeout=60)
    finally:
        # The engine unpacks its scanner runtime read-only.
        subprocess.run(['chmod', '-R', 'u+w', str(root)], check=False)
        shutil.rmtree(root)
    record = {'fixture_sha256': fixture_digest, 'files': DIRECTORIES * FILES_PER_DIRECTORY,
              'search_targets': SEARCH_TARGETS, **result, 'summary': summary(result)}
    args.output.write_text(json.dumps(record, indent=1, sort_keys=True))
    print(json.dumps(record['summary']))


if __name__ == '__main__':
    main()
