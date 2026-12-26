"""Linux IO pressure hysteresis, dynamic active-batch ceiling, and disk-heavy work classification.

Sources of truth:
- Live IO pressure: `/proc/pressure/io` `some avg60` via `read_io_some_avg60()`.
- Persisted IO pressure state (written under the queue lock, no daemon, no sample list):
  `queue.history / "io-pressure.json"` (`pressured`, `expanded`, `healthy_since`, `last_at`, `last_avg60`)
  via `advance_io_state()` / `record_io_sample()` / `read_io_state()`.
- Active batch ceiling (8 ordinarily; `min(16, ceil(slots/3))` on Linux >24 shared slots with a
  fresh 60s healthy `<5%` window and `<=15s` sample gaps): `compute_batch_limit()`.
- Cold-build warm keys: `queue.history / "warm-builds.json"` via `record_warm_build()` / `read_warm_builds()`.
- Disk-heavy classification (captures and cold builds): `is_cold_build()` / `is_disk_heavy()`.
"""

import math
import os
from pathlib import Path
import sys
import time

from verification_state import read_state, write_json

DEFAULT_MAX_ACTIVE_BATCHES = 8
MAX_EXPANDED_BATCHES = 16
EXPANSION_MIN_SLOTS = 24

IO_DISABLE_AVG60 = 10.0
IO_RESTORE_AVG60 = 5.0
IO_HEALTHY_WINDOW_SECONDS = 60.0
IO_MAX_SAMPLE_GAP_SECONDS = 15.0
WARM_BUILD_MAX_KEYS = 256

BUILD_LOCKS = frozenset({"go", "lint", "cargo", "den", "frontend"})

_IO_PSI_PATH = Path("/proc/pressure/io")


def io_pressure_path(queue):
    return queue.root / "io-pressure.json"


def warm_builds_path(queue):
    return queue.history / "warm-builds.json"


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
    if state["last_at"] is not None and sample_at < state["last_at"]:
        return state
    if avg60 is not None and (type(avg60) not in (int, float) or not math.isfinite(avg60) or avg60 < 0.0):
        avg60 = None
    sample_avg60 = None if avg60 is None else float(avg60)

    pressured = state["pressured"]
    expanded = state["expanded"]
    healthy_since = state["healthy_since"]
    last_at = state["last_at"]

    if last_at is not None and (sample_at - last_at) > IO_MAX_SAMPLE_GAP_SECONDS:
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
    fresh = last_avg60 is not None and (now - last_at) <= IO_MAX_SAMPLE_GAP_SECONDS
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


def evaluate_io_pressure(samples, *, now, platform_name=None, dedicated=False):
    """Fold ordered `{at, avg60}` observations into one state and evaluate at `now`."""
    valid = []
    for item in samples or ():
        if not isinstance(item, dict):
            continue
        at = item.get("at")
        if type(at) not in (int, float) or not math.isfinite(at) or at > now:
            continue
        valid.append((float(at), item.get("avg60")))
    valid.sort(key=lambda pair: pair[0])
    state = initial_io_state()
    for at, avg60 in valid:
        state = advance_io_state(state, at, avg60)
    return evaluate_stored_io_state(state, now=now, platform_name=platform_name, dedicated=dedicated)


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


def is_build_operation(entry):
    if not isinstance(entry, dict):
        return False
    if entry.get("build_key"):
        return True
    locks = entry.get("locks") or ()
    return any(lock in BUILD_LOCKS for lock in locks)


def build_key_for(entry, *, platform_name=None):
    """Return the canonical local warm-build key for a build stage, or None for non-build stages."""
    if not is_build_operation(entry):
        return None
    explicit = entry.get("build_key")
    if isinstance(explicit, str) and explicit.strip():
        return explicit.strip()
    name = entry.get("name")
    if not isinstance(name, str) or not name.strip():
        return None
    platform = sys.platform if platform_name is None else platform_name
    return f"{name.strip()}|{platform}"


def read_warm_builds(queue):
    """Return the set of locally observed successful build keys."""
    raw = read_state(warm_builds_path(queue))
    keys = raw.get("keys") if isinstance(raw, dict) else None
    if not isinstance(keys, dict):
        return set()
    return {k for k in keys if isinstance(k, str) and k}


def record_warm_build(queue, key, *, now=None):
    """Persist one successful local build key under the queue lock."""
    if not isinstance(key, str) or not key.strip():
        return
    at = time.time() if now is None else float(now)
    with queue.locked():
        path = warm_builds_path(queue)
        raw = read_state(path)
        keys = dict(raw.get("keys") or {}) if isinstance(raw, dict) else {}
        keys[key.strip()] = at
        if len(keys) > WARM_BUILD_MAX_KEYS:
            ranked = sorted(keys.items(), key=lambda item: item[1], reverse=True)
            keys = dict(ranked[:WARM_BUILD_MAX_KEYS])
        write_json(path, {"keys": keys, "updated_at": at})


def _non_empty_dir(path):
    try:
        return path is not None and Path(path).is_dir() and any(Path(path).iterdir())
    except OSError:
        return False


def cache_present_for(entry, *, environment=None):
    """Return True when the required local cache directory for a build operation exists and is non-empty."""
    if not isinstance(entry, dict):
        return False
    if isinstance(entry.get("cache_present"), bool):
        return entry["cache_present"]
    env = os.environ if environment is None else environment
    locks = set(entry.get("locks") or ())
    if locks & {"go", "lint"}:
        go_cache = env.get("GOCACHE") or str(Path.home() / ".cache" / "go-build")
        return _non_empty_dir(go_cache)
    if locks & {"cargo", "den", "frontend"}:
        cargo_dir = env.get("CARGO_TARGET_DIR")
        if cargo_dir:
            return _non_empty_dir(cargo_dir)
        return False
    return True


def is_cold_build(entry, *, warm_builds=None, cache_present=None, platform_name=None):
    """Return True when a build stage is cold (cache absent or build key unobserved locally)."""
    if not isinstance(entry, dict) or not is_build_operation(entry):
        return False
    if isinstance(entry.get("cold_build"), bool):
        return entry["cold_build"]
    has_cache = cache_present if isinstance(cache_present, bool) else entry.get("cache_present")
    if has_cache is False:
        return True
    key = build_key_for(entry, platform_name=platform_name)
    if key is None:
        return True
    if warm_builds is None or key not in warm_builds:
        return True
    return False


def is_disk_heavy(entry, *, warm_builds=None, cache_present=None, platform_name=None):
    """Return True for source captures and cold builds that contend heavily on disk IO."""
    if not isinstance(entry, dict):
        return False
    if entry.get("disk_heavy") is True:
        return True
    return is_capture_operation(entry) or is_cold_build(
        entry, warm_builds=warm_builds, cache_present=cache_present, platform_name=platform_name,
    )
