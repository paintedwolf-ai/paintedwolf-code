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
MEMORY_PEAK_SAMPLES = 20
MEMORY_PEAK_MIN_SAMPLES = 5
MEMORY_PEAK_KEYS = 256
MEMORY_PEAK_QUANTILE = 0.95
MEMORY_PEAK_MULTIPLIER = 1.25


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


def record_package_durations(queue, stage_key, outcomes):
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
            raw_prev = packages.get(package)
            previous = [s for s in raw_prev if type(s) in (int, float)] if isinstance(raw_prev, list) else []
            packages[package] = [*previous, round(seconds, 3)][-DURATION_SAMPLES:]
        state[stage_key] = {"packages": packages, "updated_at": time.time()}
        if len(state) > DURATION_KEYS:
            ranked = sorted(
                state.items(),
                key=lambda item: item[1].get("updated_at", 0) if isinstance(item[1], dict) else 0,
                reverse=True,
            )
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


def memory_peaks_path(queue):
    return queue.history / "memory-peaks.json"


def read_memory_peaks(queue):
    return read_state(memory_peaks_path(queue))


def _resolve_total_mib(total_mib):
    if total_mib is None:
        from verification_lifecycle.memory import host_memory_mib
        total_mib = host_memory_mib().get("total_mib")
    return total_mib if type(total_mib) is int and total_mib > 0 else None


def memory_peak_key(tool, platform_name, width, total_mib):
    if type(total_mib) is not int or total_mib <= 0:
        return None
    return f"{tool}|{platform_name}|{int(width)}|{total_mib}"


def memory_peak_samples(history, tool, platform_name, width, *, total_mib=None):
    if not isinstance(history, dict) or not tool or not platform_name or type(width) is not int or width < 1:
        return []
    key = memory_peak_key(tool, platform_name, width, total_mib)
    if key is None:
        return []
    record = history.get(key)
    values = record.get("samples") if isinstance(record, dict) else None
    if not isinstance(values, list):
        return []
    return [math.ceil(value) for value in values
            if type(value) in (int, float) and math.isfinite(value) and value > 0]


def record_memory_peak(queue, tool, platform_name, width, peak_mib, *, total_mib=None):
    """Record a clean aggregate process-tree RSS peak in MiB keyed by (tool, platform, width, total_mib)."""
    if (not isinstance(tool, str) or not tool.strip()
            or not isinstance(platform_name, str) or not platform_name.strip()
            or type(width) is not int or width < 1
            or type(peak_mib) not in (int, float) or not math.isfinite(peak_mib) or peak_mib <= 0):
        return
    key = memory_peak_key(tool.strip(), platform_name.strip(), width, _resolve_total_mib(total_mib))
    if key is None:
        return
    sample = math.ceil(peak_mib)
    with queue.locked():
        path = memory_peaks_path(queue)
        history = read_state(path)
        record = history.get(key)
        values = record.get("samples") if isinstance(record, dict) else None
        previous = (
            [math.ceil(v) for v in values if type(v) in (int, float) and math.isfinite(v) and v > 0]
            if isinstance(values, list) else []
        )
        history[key] = {"samples": [*previous, sample][-MEMORY_PEAK_SAMPLES:],
                        "updated_at": time.time()}
        if len(history) > MEMORY_PEAK_KEYS:
            ranked = sorted(history.items(), key=lambda item: item[1].get("updated_at", 0), reverse=True)
            history = dict(ranked[:MEMORY_PEAK_KEYS])
        write_json(path, history)


def memory_peak_p95_mib(history, tool, platform_name, width, *, total_mib=None):
    """After five clean samples, return the nearest-rank p95 of the last 20 in MiB."""
    values = sorted(memory_peak_samples(history, tool, platform_name, width, total_mib=total_mib))
    if len(values) < MEMORY_PEAK_MIN_SAMPLES:
        return None
    index = min(len(values) - 1, math.ceil(MEMORY_PEAK_QUANTILE * len(values)) - 1)
    return values[index]


def memory_peak_estimate_mib(history, tool, platform_name, width, *, total_mib=None):
    """After five clean samples, return ceil(1.25 * nearest-rank p95 of the last 20)."""
    p95 = memory_peak_p95_mib(history, tool, platform_name, width, total_mib=total_mib)
    return None if p95 is None else math.ceil(MEMORY_PEAK_MULTIPLIER * p95)
