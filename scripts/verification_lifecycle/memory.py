"""Host memory probing, process-tree RSS attribution, and per-operation memory charges.

Memory sources of truth:
- Physical RAM and enclosing cgroup limit (never swap): `host_memory_mib()`.
- System reserve: `max(2 GiB, ceil(15% of total))` via `system_reserve_mib()`.
- Seed operation memory floors: `SEED_MEMORY_FLOORS_MIB` (`7 GiB` arch-lint, `11 GiB` lint:full).
- Per-operation charge: `operation_memory_charge()` = `max(2 GiB * workers, floor, observed p95 * 1.25)`.
- Live attributable resident usage: `attribute_running_rss()` reads runner-recorded RSS from each operation.
"""

import math
import os
from pathlib import Path
import subprocess
import sys
import time

from verification_history import memory_peak_estimate_mib, memory_peak_p95_mib

BYTES_PER_MIB = 1 << 20
MIB_PER_GIB = 1024
MEMORY_PER_WORKER_MIB = 2 * MIB_PER_GIB
SYSTEM_RESERVE_MIN_MIB = 2 * MIB_PER_GIB
SYSTEM_RESERVE_RATIO = 0.15
RSS_SAMPLE_INTERVAL_SECONDS = 1.0
# Keep a runner's last RSS sample fresh for 5 sampling intervals so one slow sample does not
# drop attribution, while a stalled runner becomes unknown promptly.
RSS_STALE_SECONDS = 5 * RSS_SAMPLE_INTERVAL_SECONDS

# Architecture lint peaked at 6.57 GiB (6,893,344 KB) after single-pass loading.
ARCH_LINT_INITIAL_MIB = 7 * MIB_PER_GIB

# Full Go lint peaked at 10,963 MiB with one worker and 11,672 MiB with two;
# analysis_width() reads these alongside MEMORY_PER_WORKER_MIB from this module.
LINT_FULL_INITIAL_MIB = 11 * MIB_PER_GIB
LINT_FULL_WORKER_STEP_MIB = 768

SEED_MEMORY_FLOORS_MIB = {
    "arch-lint:changes": ARCH_LINT_INITIAL_MIB,
    "arch-lint:report": ARCH_LINT_INITIAL_MIB,
    "lint:full": LINT_FULL_INITIAL_MIB,
}


def round_up_mib(value):
    if value is None or type(value) not in (int, float) or not math.isfinite(value) or value <= 0:
        return 0
    return math.ceil(value)


def system_reserve_mib(total_mib):
    if total_mib is None or type(total_mib) not in (int, float) or not math.isfinite(total_mib) or total_mib < 0:
        return None
    return max(SYSTEM_RESERVE_MIN_MIB, math.ceil(total_mib * SYSTEM_RESERVE_RATIO))


def memory_budget_mib(total_mib):
    reserve = system_reserve_mib(total_mib)
    if reserve is None:
        return None
    return max(0, int(total_mib) - reserve)


_CGROUP_V2_ROOT = Path("/sys/fs/cgroup")
_CGROUP_V1_ROOT = Path("/sys/fs/cgroup/memory")
_PROC_SELF_CGROUP = Path("/proc/self/cgroup")
_MEMINFO_PATH = Path("/proc/meminfo")


def _read_cgroup_int(path):
    try:
        raw = Path(path).read_text(encoding="utf-8").strip()
    except OSError:
        return None
    if not raw or raw == "max" or not raw.isdigit():
        return None
    value = int(raw)
    # cgroup v1 reports values near 2^63 when effectively unlimited.
    if not (0 < value < (1 << 60)):
        return None
    return value


def _read_cgroup_stat_int(path, keys):
    """Read the first matching non-negative integer counter from a cgroup memory.stat file."""
    try:
        text = Path(path).read_text(encoding="utf-8")
    except OSError:
        return None
    stats = {}
    for line in text.splitlines():
        parts = line.split()
        if len(parts) == 2 and parts[1].isdigit():
            stats[parts[0]] = int(parts[1])
    for key in keys:
        if key in stats:
            return stats[key]
    return None


def _self_cgroup_paths():
    """Return (v2_rel_path, v1_memory_rel_path) parsed from /proc/self/cgroup."""
    v2_rel = ""
    v1_rel = ""
    try:
        text = _PROC_SELF_CGROUP.read_text(encoding="utf-8")
    except OSError:
        return v2_rel, v1_rel
    for line in text.splitlines():
        parts = line.split(":", 2)
        if len(parts) != 3:
            continue
        hierarchy, controllers, path = parts
        if hierarchy == "0" and controllers == "":
            v2_rel = path.strip()
        elif "memory" in controllers.split(","):
            v1_rel = path.strip()
    return v2_rel, v1_rel


def _cgroup_hierarchy_dirs(root, rel_path):
    """Return cgroup directories from the process's own group up to `root` (inclusive)."""
    cleaned = (rel_path or "").strip("/")
    if not cleaned:
        return [root]
    parts = [part for part in cleaned.split("/") if part and part not in (".", "..")]
    dirs = []
    for end in range(len(parts), 0, -1):
        dirs.append(root.joinpath(*parts[:end]))
    dirs.append(root)
    return dirs


def _cgroup_hierarchy_bounds(dirs, limit_name, current_name, stat_keys):
    """Walk `dirs` and return (min_limit_bytes, min_free_bytes) across groups with finite limits.
    A group whose usage cannot be read still constrains total_limit and contributes nothing to free."""
    min_limit = None
    min_free = None
    for directory in dirs:
        limit = _read_cgroup_int(directory / limit_name)
        if limit is None:
            continue
        if min_limit is None or limit < min_limit:
            min_limit = limit
        current = _read_cgroup_int(directory / current_name)
        if current is not None:
            reclaimable = _read_cgroup_stat_int(directory / "memory.stat", stat_keys)
            if reclaimable is not None:
                current = max(0, current - reclaimable)
            free = max(0, limit - current)
            if min_free is None or free < min_free:
                min_free = free
    if min_limit is not None and min_free is not None:
        min_free = min(min_free, min_limit)
    return min_limit, min_free


def _cgroup_memory_limits():
    """Return (min_limit_bytes, min_free_bytes) along the process's Linux cgroup hierarchy,
    subtracting each group's reclaimable file cache."""
    v2_rel, v1_rel = _self_cgroup_paths()
    v2_limit, v2_free = _cgroup_hierarchy_bounds(
        _cgroup_hierarchy_dirs(_CGROUP_V2_ROOT, v2_rel),
        "memory.max", "memory.current", ("inactive_file",),
    )
    if v2_limit is not None:
        return v2_limit, v2_free
    return _cgroup_hierarchy_bounds(
        _cgroup_hierarchy_dirs(_CGROUP_V1_ROOT, v1_rel),
        "memory.limit_in_bytes", "memory.usage_in_bytes", ("total_inactive_file", "inactive_file"),
    )


def _os_critical_memory_pressure():
    """Detect OS-reported critical memory pressure without raising."""
    if sys.platform == "darwin":
        try:
            result = subprocess.run(
                ["sysctl", "-n", "kern.memorystatus_vm_pressure_level"],
                capture_output=True, text=True, timeout=2,
            )
            if result.returncode == 0 and result.stdout.strip().isdigit():
                return int(result.stdout.strip()) >= 4
        except (OSError, subprocess.SubprocessError):
            return False
    psi = Path("/proc/pressure/memory")
    if psi.is_file():
        try:
            for line in psi.read_text(encoding="utf-8").splitlines():
                if not line.startswith("full "):
                    continue
                for token in line.split()[1:]:
                    if token.startswith("avg10="):
                        return float(token.split("=", 1)[1]) >= 50.0
        except (OSError, ValueError):
            return False
    return False


def host_memory_mib():
    """Read physical/enclosing memory totals and available memory in MiB (never swap) without raising."""
    total_bytes = None
    available_bytes = None
    meminfo = _MEMINFO_PATH
    if meminfo.is_file():
        try:
            for line in meminfo.read_text(encoding="utf-8").splitlines():
                key, _, rest = line.partition(":")
                parts = rest.split()
                if not parts or not parts[0].isdigit():
                    continue
                if key == "MemTotal":
                    total_bytes = int(parts[0]) * 1024
                elif key == "MemAvailable":
                    available_bytes = int(parts[0]) * 1024
        except OSError:
            pass
    if total_bytes is None:
        try:
            total_bytes = os.sysconf("SC_PAGE_SIZE") * os.sysconf("SC_PHYS_PAGES")
        except (AttributeError, ValueError, OSError):
            total_bytes = None
    cgroup_limit, cgroup_free = _cgroup_memory_limits()
    if cgroup_limit is not None:
        total_bytes = cgroup_limit if total_bytes is None else min(total_bytes, cgroup_limit)
        if cgroup_free is not None:
            available_bytes = cgroup_free if available_bytes is None else min(available_bytes, cgroup_free)
        elif available_bytes is not None:
            available_bytes = min(available_bytes, total_bytes)
    total_mib = total_bytes // BYTES_PER_MIB if total_bytes is not None else None
    available_mib = available_bytes // BYTES_PER_MIB if available_bytes is not None else None
    return {
        "total_mib": total_mib,
        "available_mib": available_mib,
        "reserve_mib": system_reserve_mib(total_mib),
        "budget_mib": memory_budget_mib(total_mib),
        "critical_pressure": _os_critical_memory_pressure(),
    }


def seed_floor_mib(name):
    """Return the seed memory floor in MiB for an operation name, or None."""
    if not isinstance(name, str) or not name.strip():
        return None
    best = SEED_MEMORY_FLOORS_MIB.get(name.strip())
    for part in name.split(","):
        floor = SEED_MEMORY_FLOORS_MIB.get(part.strip())
        if floor is not None and (best is None or floor > best):
            best = floor
    return best


def operation_floor_mib(entry):
    """Return (floor_mib, source) from explicit spec floor and seed floors."""
    floor_mib = 0
    source = None
    explicit = entry.get("memory_floor_mib")
    if type(explicit) in (int, float) and math.isfinite(explicit) and explicit > 0:
        floor_mib = math.ceil(explicit)
        source = "spec_floor"
    seed = seed_floor_mib(entry.get("name", ""))
    if seed is not None and seed >= floor_mib:
        floor_mib = seed
        source = "seed_floor"
    return floor_mib, source


def is_unclassifiable_legacy(entry):
    """Return True when a running operation lacks the facts needed for conservative memory charging."""
    if entry.get("memory_classifiable") is False or entry.get("memory_unclassifiable") is True:
        return True
    if entry.get("metadata_status") == "unreadable":
        return True
    workers = entry.get("workers")
    if type(workers) is not int or workers < 1:
        return True
    if entry.get("memory_mib") is None:
        name = entry.get("name")
        if not isinstance(name, str) or not name.strip():
            return True
    return False


def operation_measured_peak_mib(entry, workers=None, *, memory_history=None, platform_name=None,
                                total_mib=None):
    """Return the unmargined nearest-rank p95 measured peak in MiB, or None if unavailable."""
    if not memory_history or not isinstance(entry.get("name"), str) or not entry["name"].strip():
        return None
    width = entry.get("workers") if workers is None else workers
    if type(width) is not int or width < 1:
        width = 1
    return memory_peak_p95_mib(
        memory_history, entry["name"].strip(), platform_name or sys.platform, width,
        total_mib=total_mib,
    )


def operation_memory_charge(entry, workers=None, *, memory_history=None, platform_name=None,
                            total_mib=None):
    """Return (charge_mib, source) for an operation at `workers` (defaulting to entry['workers'])."""
    entry_workers = entry.get("workers")
    width = entry_workers if workers is None else workers
    if type(width) is not int or width < 1:
        width = 1
    recorded = entry.get("memory_mib")
    recorded_source = entry.get("memory_source")
    if (entry.get("state") == "running" and workers is None
            and type(recorded) in (int, float) and math.isfinite(recorded) and recorded > 0):
        return math.ceil(recorded), recorded_source or "recorded"

    worker_charge = width * MEMORY_PER_WORKER_MIB
    floor_mib, floor_source = operation_floor_mib(entry)
    if (type(recorded) in (int, float) and math.isfinite(recorded) and recorded > 0
            and recorded_source is None and width == entry_workers and math.ceil(recorded) > floor_mib):
        floor_mib = math.ceil(recorded)
        floor_source = "spec_floor"

    if entry.get("state") == "running" and recorded is None:
        if floor_mib > worker_charge:
            return floor_mib, "legacy_seed_floor" if floor_source == "seed_floor" else "legacy_default"
        return worker_charge, "legacy_default"

    observed = None
    if memory_history and isinstance(entry.get("name"), str) and entry["name"].strip():
        observed = memory_peak_estimate_mib(
            memory_history, entry["name"].strip(), platform_name or sys.platform, width,
            total_mib=total_mib,
        )

    charge = worker_charge
    source = "worker_default"
    if floor_mib > charge:
        charge = floor_mib
        source = floor_source or "spec_floor"
    if observed is not None and observed > charge:
        charge = observed
        source = "observed_peak"
    return charge, source


def _linux_process_table():
    proc = Path("/proc")
    if not proc.is_dir():
        return None
    table = {}
    try:
        entries = list(proc.iterdir())
    except OSError:
        return None
    for item in entries:
        if not item.name.isdigit():
            continue
        pid = int(item.name)
        try:
            text = (item / "status").read_text(encoding="utf-8", errors="replace")
        except OSError:
            continue
        ppid = None
        rss_kib = 0
        for line in text.splitlines():
            if line.startswith("PPid:"):
                parts = line.split()
                if len(parts) >= 2 and parts[1].isdigit():
                    ppid = int(parts[1])
            elif line.startswith("VmRSS:"):
                parts = line.split()
                if len(parts) >= 2 and parts[1].isdigit():
                    rss_kib = int(parts[1])
        if ppid is not None:
            table[pid] = (ppid, rss_kib)
    return table if table else None


def _ps_process_table():
    if os.name == "nt":
        return None
    try:
        result = subprocess.run(
            ["ps", "-ax", "-o", "pid=,ppid=,rss="],
            capture_output=True, text=True, timeout=3, env={**os.environ, "LC_ALL": "C"},
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if result.returncode != 0:
        return None
    table = {}
    for line in result.stdout.splitlines():
        parts = line.split()
        if len(parts) != 3 or not all(part.isdigit() for part in parts):
            continue
        pid, ppid, rss_kib = map(int, parts)
        table[pid] = (ppid, rss_kib)
    return table if table else None


def process_table():
    if sys.platform.startswith("linux"):
        table = _linux_process_table()
        if table is not None:
            return table
    return _ps_process_table()


def process_tree_rss_mib(root_pid, table=None):
    """Return aggregate resident memory in MiB (rounded up) for `root_pid` and all its descendants."""
    if type(root_pid) is not int or root_pid <= 0:
        return None
    if table is None:
        table = process_table()
    if not table or root_pid not in table:
        return None
    children = {}
    for pid, (ppid, _) in table.items():
        children.setdefault(ppid, []).append(pid)
    seen = {root_pid}
    stack = [root_pid]
    total_kib = 0
    while stack:
        pid = stack.pop()
        total_kib += table[pid][1]
        for child in children.get(pid, ()):
            if child not in seen:
                seen.add(child)
                stack.append(child)
    return (total_kib + 1023) // 1024


def attribute_running_rss(operations, *, now=None):
    """Read fresh runner-recorded RSS in MiB for every running operation, or None if any is missing or stale."""
    running = [op for op in operations if op.get("state") == "running"]
    if not running:
        return {}
    at = time.time() if now is None else float(now)
    result = {}
    for op in running:
        ticket = op.get("ticket")
        rss = op.get("current_rss_mib")
        sampled_at = op.get("rss_sampled_at")
        if (not ticket
                or type(rss) not in (int, float) or not math.isfinite(rss) or rss < 0
                or type(sampled_at) not in (int, float) or not math.isfinite(sampled_at)):
            return None
        age = at - float(sampled_at)
        if age < 0 or age > RSS_STALE_SECONDS:
            return None
        result[ticket] = math.ceil(rss)
    return result
