"""Scoped runs contribute package timings, never whole-target samples."""

import heapq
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
    return valid_samples(values)


def valid_samples(values):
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
    return upper_quantile(samples(history, name))


def upper_quantile(samples):
    values = sorted(samples)
    if len(values) < MIN_SAMPLES:
        return None
    return values[min(len(values) - 1, math.ceil(ESTIMATE_QUANTILE * len(values)) - 1)]


def durations_path(queue):
    return queue.history / "package-durations.json"


def record_package_durations(queue, stage_key, outcomes, stage_seconds=None):
    # Only a package that ran to a pass measured its own runtime; a failure or a backstop kill did not.
    measured = {package: event["elapsed"] for package, event in outcomes.items()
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
        setup = valid_samples(stage.get("setup"))
        if stage_seconds is not None:
            # Charge all wall time outside the longest package to setup,
            # including build and any serial tail.
            setup.append(round(max(0, stage_seconds - max(measured.values())), 3))
        state[stage_key] = {"packages": packages, "setup": setup[-DURATION_SAMPLES:], "updated_at": time.time()}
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


def scoped_estimate(record, packages, workers):
    """List-schedule upper quantiles, including the time outside the longest package."""
    setup = upper_quantile(valid_samples(record.get("setup")))
    history = record.get("packages")
    if setup is None or not packages or not isinstance(history, dict):
        return None
    durations = [upper_quantile(valid_samples(history.get(name))) for name in packages]
    if None in durations:
        return None
    slots = [0.0] * min(workers, len(durations))
    for duration in sorted(durations, reverse=True):
        heapq.heapreplace(slots, slots[0] + duration)
    return setup + max(slots)
