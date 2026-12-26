"""Linux IO pressure hysteresis, dynamic active-batch ceiling, and disk-heavy work classification.

Sources of truth:
- Live IO pressure: `/proc/pressure/io` `some avg60` via `read_io_some_avg60()`.
- Persisted IO pressure state (written under the queue lock, no daemon, no sample list):
  `queue.root / "io-pressure.json"` (`pressured`, `expanded`, `healthy_since`, `last_at`, `last_avg60`)
  via `advance_io_state()` / `record_io_sample()` / `read_io_state()`.
- Active batch ceiling (8 ordinarily; `min(16, ceil(slots/3))` on Linux >24 shared slots with a
  fresh 60s healthy `<5%` window and `<=15s` sample gaps): `compute_batch_limit()`.
- Cold-build warm keys: `queue.history / "warm-builds.json"` via `record_warm_build()` / `read_warm_builds()`.
- Disk-heavy classification (captures and cold builds): `is_cold_build()` / `is_disk_heavy()`.
"""

import json
import math
import os
from pathlib import Path
import stat
import sys
import time

from artifact_paths import COMPILER_CACHES, compiler_cache_path
from verification_state import read_state, write_json

DEFAULT_MAX_ACTIVE_BATCHES = 8
MAX_EXPANDED_BATCHES = 16
EXPANSION_MIN_SLOTS = 24

IO_DISABLE_AVG60 = 10.0
IO_RESTORE_AVG60 = 5.0
IO_HEALTHY_WINDOW_SECONDS = 60.0
IO_MAX_SAMPLE_GAP_SECONDS = 15.0
WARM_BUILD_MAX_KEYS = 256
WARM_BUILD_FILE = "warm-builds.json"

VALID_BUILD_CACHES = COMPILER_CACHES

_IO_PSI_PATH = Path("/proc/pressure/io")


def io_pressure_path(queue):
    return queue.root / "io-pressure.json"


def warm_builds_path(queue):
    return queue.history / WARM_BUILD_FILE


def initial_io_state():
    """Return the initial stored IO pressure state before any sample has been observed."""
    return {
        "pressured": False,
        "expanded": False,
        "healthy_since": None,
        "last_at": None,
        "last_avg60": None,
    }


def _normalize_stored_state(raw):
    if not isinstance(raw, dict):
        return initial_io_state()
    healthy_since = raw.get("healthy_since")
    if type(healthy_since) not in (int, float) or not math.isfinite(healthy_since):
        healthy_since = None
    last_at = raw.get("last_at")
    if type(last_at) not in (int, float) or not math.isfinite(last_at):
        last_at = None
    last_avg60 = raw.get("last_avg60")
    if type(last_avg60) not in (int, float) or not math.isfinite(last_avg60) or last_avg60 < 0.0:
        last_avg60 = None
    return {
        "pressured": bool(raw.get("pressured", False)),
        "expanded": bool(raw.get("expanded", False)),
        "healthy_since": None if healthy_since is None else float(healthy_since),
        "last_at": None if last_at is None else float(last_at),
        "last_avg60": None if last_avg60 is None else float(last_avg60),
    }


def read_io_some_avg60():
    """Read Linux `/proc/pressure/io` `some avg60` percentage without raising, or None if unavailable."""
    if not _IO_PSI_PATH.is_file():
        return None
    try:
        for line in _IO_PSI_PATH.read_text(encoding="utf-8").splitlines():
            if not line.startswith("some "):
                continue
            for token in line.split()[1:]:
                if token.startswith("avg60="):
                    value = float(token.split("=", 1)[1])
                    if math.isfinite(value) and value >= 0.0:
                        return value
    except (OSError, ValueError):
        return None
    return None


def advance_io_state(stored, at, avg60):
    """Advance stored IO pressure state by one `(at, avg60)` observation without retaining a sample list."""
    state = _normalize_stored_state(stored)
    if type(at) not in (int, float) or not math.isfinite(at):
        return state
    sample_at = float(at)
    if avg60 is not None and (type(avg60) not in (int, float) or not math.isfinite(avg60) or avg60 < 0.0):
        avg60 = None
    sample_avg60 = None if avg60 is None else float(avg60)

    pressured = state["pressured"]
    expanded = state["expanded"]
    healthy_since = state["healthy_since"]
    last_at = state["last_at"]

    if last_at is not None and (sample_at < last_at or (sample_at - last_at) > IO_MAX_SAMPLE_GAP_SECONDS):
        healthy_since = None
        expanded = False
    if sample_avg60 is None:
        healthy_since = None
        expanded = False
    elif sample_avg60 >= IO_DISABLE_AVG60:
        pressured = True
        expanded = False
        healthy_since = None
    elif sample_avg60 < IO_RESTORE_AVG60:
        if healthy_since is None:
            healthy_since = sample_at
        if (sample_at - healthy_since) >= IO_HEALTHY_WINDOW_SECONDS:
            pressured = False
            expanded = True
    else:
        # Hysteresis band [5%, 10%): cannot build a restore window, keeps prior expanded/pressured state.
        healthy_since = None

    return {
        "pressured": pressured,
        "expanded": expanded,
        "healthy_since": healthy_since,
        "last_at": sample_at,
        "last_avg60": sample_avg60,
    }


def evaluate_stored_io_state(stored, *, now, platform_name=None, dedicated=False):
    """Evaluate admission IO pressure view at `now` from one stored state dict."""
    platform = sys.platform if platform_name is None else platform_name
    if dedicated or platform != "linux":
        return {
            "supported": False,
            "fresh": False,
            "expansion_allowed": False,
            "io_pressured": False,
            "avg60": None,
            "healthy_seconds": 0.0,
            "reason": "dedicated" if dedicated else "unsupported_platform",
        }
    state = _normalize_stored_state(stored)
    last_at = state["last_at"]
    last_avg60 = state["last_avg60"]
    if last_at is None:
        return {
            "supported": True,
            "fresh": False,
            "expansion_allowed": False,
            "io_pressured": state["pressured"],
            "avg60": None,
            "healthy_seconds": 0.0,
            "reason": "missing_telemetry",
        }
    age = now - last_at
    fresh = last_avg60 is not None and 0.0 <= age <= IO_MAX_SAMPLE_GAP_SECONDS
    pressured = state["pressured"]
    expanded = state["expanded"] if fresh else False
    healthy_since = state["healthy_since"] if fresh else None
    if not fresh:
        reason = "missing_telemetry" if last_avg60 is None else "stale_telemetry"
    elif pressured:
        reason = "io_pressure"
    elif expanded:
        reason = "healthy"
    else:
        reason = "warming_window"
    healthy_seconds = max(0.0, last_at - healthy_since) if healthy_since is not None else 0.0
    return {
        "supported": True,
        "fresh": fresh,
        "expansion_allowed": expanded,
        "io_pressured": pressured,
        "avg60": last_avg60 if fresh else None,
        "healthy_seconds": round(healthy_seconds, 3),
        "reason": reason,
    }


def read_stored_io_state_path(path):
    """Read a persisted IO pressure state dict from `path` without mutating it."""
    return _normalize_stored_state(read_state(Path(path)))


def read_stored_io_state(queue):
    """Read the persisted IO pressure state dict without mutating queue state."""
    return read_stored_io_state_path(io_pressure_path(queue))


_UNSET = object()


def record_io_sample(queue, *, now=None, avg60=_UNSET, platform_name=None, dedicated=False):
    """Advance and persist the stored IO pressure state under the caller's queue lock (no daemon)."""
    at = time.time() if now is None else float(now)
    platform = sys.platform if platform_name is None else platform_name
    if dedicated or platform != "linux":
        return evaluate_stored_io_state(initial_io_state(), now=at, platform_name=platform, dedicated=dedicated)
    value = read_io_some_avg60() if avg60 is _UNSET else avg60
    updated = advance_io_state(read_stored_io_state(queue), at, value)
    write_json(io_pressure_path(queue), updated)
    return evaluate_stored_io_state(updated, now=at, platform_name=platform, dedicated=dedicated)


def read_io_state(queue, *, now=None, platform_name=None, dedicated=False):
    """Read and evaluate the persisted IO pressure state without mutating queue state."""
    at = time.time() if now is None else float(now)
    return evaluate_stored_io_state(
        read_stored_io_state(queue), now=at, platform_name=platform_name, dedicated=dedicated,
    )


def compute_batch_limit(capacity_limit, *, io_state=None, dedicated=False, platform_name=None):
    """Return active batch ceiling: 8 ordinarily, up to min(16, ceil(slots/3)) on Linux >24 shared slots."""
    platform = sys.platform if platform_name is None else platform_name
    if dedicated or platform != "linux":
        return DEFAULT_MAX_ACTIVE_BATCHES
    if type(capacity_limit) is not int or capacity_limit <= EXPANSION_MIN_SLOTS:
        return DEFAULT_MAX_ACTIVE_BATCHES
    if not (isinstance(io_state, dict) and io_state.get("expansion_allowed")):
        return DEFAULT_MAX_ACTIVE_BATCHES
    return min(MAX_EXPANDED_BATCHES, math.ceil(capacity_limit / 3))


def is_capture_operation(entry):
    if not isinstance(entry, dict):
        return False
    return entry.get("locks") == ["snapshot"] or entry.get("name") == "Source capture"


def resolve_build_cache_paths(caches, *, repo_root=None, environment=None):
    """Resolve plan compiler-cache names once into canonical folder paths for this checkout and environment."""
    if not isinstance(caches, (list, tuple)):
        return []
    return sorted({
        str(compiler_cache_path(cache, repo_root, environment=environment))
        for cache in caches
    })


def entry_build_cache_paths(entry):
    """Return the tuple of resolved compiler-cache folder paths carried by `entry`."""
    if not isinstance(entry, dict):
        return ()
    raw = entry.get("build_cache_paths")
    return tuple(p for p in raw if isinstance(p, str) and p) if isinstance(raw, list) else ()


def is_build_operation(entry):
    """Return True when `entry` carries one or more resolved compiler-cache folders."""
    return bool(entry_build_cache_paths(entry))


def build_keys_for(entry):
    """Return canonical warm-build keys (one per resolved cache folder) for a build operation."""
    return entry_build_cache_paths(entry)


def _dir_identity(path):
    """Return (st_dev, st_ino) for an existing directory, or None when absent or unreadable."""
    try:
        st = Path(path).stat()
        return (st.st_dev, st.st_ino) if stat.S_ISDIR(st.st_mode) else None
    except OSError:
        return None


def read_warm_builds_path(path):
    """Return `{folder: (dev, ino)}` from `path`, `{}` when absent, or `None` when unreadable."""
    path = Path(path)
    if not path.exists():
        return {}
    try:
        raw = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None
    if not isinstance(raw, dict):
        return None
    keys = raw.get("keys")
    if not isinstance(keys, dict):
        return None
    warm = {}
    for folder, meta in keys.items():
        if (isinstance(folder, str) and folder and isinstance(meta, dict)
                and type(meta.get("dev")) is int and type(meta.get("ino")) is int):
            warm[folder] = (meta["dev"], meta["ino"])
    return warm


def read_warm_builds(queue):
    """Return `{folder: (dev, ino)}` of locally observed warm build folders, or `None` if unreadable."""
    return read_warm_builds_path(warm_builds_path(queue))


def record_warm_build(queue, key, *, now=None):
    """Persist one successful local build folder with its `(dev, ino)` identity under the queue lock."""
    if not isinstance(key, str) or not key.strip():
        return
    folder = key.strip()
    ident = _dir_identity(folder)
    if ident is None:
        return
    at = time.time() if now is None else float(now)
    with queue.locked():
        path = warm_builds_path(queue)
        raw = read_state(path)
        keys = dict(raw.get("keys") or {}) if isinstance(raw, dict) else {}
        keys[folder] = {"at": at, "dev": ident[0], "ino": ident[1]}
        if len(keys) > WARM_BUILD_MAX_KEYS:
            def _rank(item):
                val = item[1]
                return val.get("at", 0.0) if isinstance(val, dict) else (val if isinstance(val, (int, float)) else 0.0)
            ranked = sorted(keys.items(), key=_rank, reverse=True)
            keys = dict(ranked[:WARM_BUILD_MAX_KEYS])
        write_json(path, {"keys": keys, "updated_at": at})


def record_warm_builds(queue, entry, *, now=None):
    """Persist warm-build folder identities for every resolved cache folder carried by `entry`."""
    for key in build_keys_for(entry):
        record_warm_build(queue, key, now=now)


def _non_empty_dir(path):
    try:
        return path is not None and Path(path).is_dir() and any(Path(path).iterdir())
    except OSError:
        return False


def cache_present_for(entry):
    """Return True when every resolved build cache folder exists and is non-empty."""
    paths = entry_build_cache_paths(entry)
    if not paths:
        return True
    return all(_non_empty_dir(path) for path in paths)


def is_cold_build(entry, *, warm_builds=None, cache_present=None):
    """Return True if cold, False if warm, or None if unknown (unreadable warm list without recorded state).

    For running/finished entries (and trace rows with a recorded decision), returns `entry["cold_build"]`
    directly. For waiting entries, checks folder existence and `(dev, ino)` identity against `warm_builds`.
    """
    if not is_build_operation(entry):
        return False
    if isinstance(entry.get("cold_build"), bool):
        return entry["cold_build"]
    if cache_present is False:
        return True
    if warm_builds is None:
        return None
    keys = build_keys_for(entry)
    if not keys:
        return False
    if cache_present is None and not cache_present_for(entry):
        return True
    if isinstance(warm_builds, dict):
        for path in keys:
            recorded = warm_builds.get(path)
            if recorded is None:
                return True
            if cache_present is None and _dir_identity(path) != recorded:
                return True
        return False
    return any(path not in warm_builds for path in keys)


def is_disk_heavy(entry, *, warm_builds=None, cache_present=None):
    """Return True for source captures and cold builds that contend heavily on disk IO."""
    if not isinstance(entry, dict):
        return False
    return is_capture_operation(entry) or (
        is_cold_build(entry, warm_builds=warm_builds, cache_present=cache_present) is True
    )
