"""Runtimes of passing whole-target runs per operation name: the baseline for advisories, backfill,
and stage priority. A failed or scoped run measures something else, so it is never recorded."""

import math
import time

from verification_state import read_state, write_json

HISTORY_LIMIT = 32
HISTORY_NAMES = 128
DURATION_SAMPLES = 8
DURATION_KEYS = 64
MIN_SAMPLES = 3
# Backfill and priority plan against a slow run, not a typical one.
ESTIMATE_QUANTILE = 0.9


def history_path(queue):
    return queue.history / "durations.json"


def read_history(queue):
    return read_state(history_path(queue))


def samples(history, name):
    record = history.get(name)
    values = record.get("samples") if isinstance(record, dict) else None
    if not isinstance(values, list):
        return []
    return [value for value in values if type(value) in (int, float) and math.isfinite(value) and value >= 0]


def record_duration(queue, names, seconds):
    if not names or type(seconds) not in (int, float) or not 0 <= seconds < 86400:
        return
    key = ", ".join(names)
    with queue.locked():
        path = history_path(queue)
        history = read_state(path)
        history[key] = {"samples": [*samples(history, key), round(seconds, 3)][-HISTORY_LIMIT:],
                        "updated_at": time.time()}
        if len(history) > HISTORY_NAMES:
            ranked = sorted(history.items(), key=lambda item: item[1].get("updated_at", 0), reverse=True)
            history = dict(ranked[:HISTORY_NAMES])
        write_json(path, history)


def median(values):
    ordered = sorted(values)
    if not ordered:
        return None
    middle = len(ordered) // 2
    return ordered[middle] if len(ordered) % 2 else (ordered[middle - 1] + ordered[middle]) / 2


def typical(history, name):
    values = samples(history, name)
    return median(values) if len(values) >= MIN_SAMPLES else None


def estimate(history, name):
    """Nearest-rank upper quantile; a name without enough completed runs has no estimate."""
    values = sorted(samples(history, name))
    if len(values) < MIN_SAMPLES:
        return None
    return values[min(len(values) - 1, math.ceil(ESTIMATE_QUANTILE * len(values)) - 1)]


def durations_path(queue):
    return queue.history / "package-durations.json"


def package_work(event, tests):
    """Seconds a package needs on one worker. Given several it finishes sooner without needing less, so
    its wall time says how it was run; `tests`, the sum of its tests' own times, and its processor time do
    not. Wall time stands in for a package whose stage ended without a report of its tests."""
    return max(event["elapsed"] if tests is None else tests, sum((event.get("cpu") or {}).values()))


def record_package_durations(queue, stage_key, outcomes, tests):
    # Only a package that ran to a pass measured its own runtime; a failure or a backstop kill did not.
    measured = {package: package_work(event, tests.get(package)) for package, event in outcomes.items()
                if event.get("exit_code") == 0 and type(event.get("elapsed")) in (int, float) and event["elapsed"] >= 0}
    if not measured:
        return
    with queue.locked():
        state = read_state(durations_path(queue))
        stage = state.get(stage_key) if isinstance(state.get(stage_key), dict) else {}
        packages = stage.get("packages") if isinstance(stage.get("packages"), dict) else {}
        for package, seconds in measured.items():
            previous = [s for s in packages.get(package, []) if type(s) in (int, float)]
            packages[package] = [*previous, round(seconds, 3)][-DURATION_SAMPLES:]
        state[stage_key] = {"packages": packages, "updated_at": time.time()}
        if len(state) > DURATION_KEYS:
            ranked = sorted(state.items(), key=lambda item: item[1].get("updated_at", 0), reverse=True)
            state = dict(ranked[:DURATION_KEYS])
        write_json(durations_path(queue), state)


def package_durations(queue, stage_key):
    stage = read_state(durations_path(queue)).get(stage_key)
    packages = stage.get("packages", {}) if isinstance(stage, dict) else {}
    result = {}
    for package, values in packages.items():
        values = sorted(v for v in values if type(v) in (int, float)) if isinstance(values, list) else []
        if values:
            result[package] = values[len(values) // 2]
    return result
