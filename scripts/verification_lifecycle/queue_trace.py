"""Record changes at the queue boundary without taking leases or running stale-entry recovery."""

import json
import math
import os
from pathlib import Path
import sys
import time

from verification_lifecycle.admission import batch_limit, host_memory_mib
from artifact_paths import user_cache_base
from verification_lifecycle.grants import minimum
from verification_lifecycle.io_pressure import (
    WARM_BUILD_FILE,
    advance_io_state,
    is_build_operation,
    is_cold_build,
    read_io_some_avg60,
    read_stored_io_state_path,
    read_warm_builds_path,
)
from verification_lifecycle.thinmint import scheduler_revision
from verification_plan import stage_key
from verification_resources import capacity, dedicated_host


FIELDS = ("ticket", "name", "kind", "batch", "members", "phase", "state", "order", "queued_at",
          "started_at", "estimate", "locks", "shared_locks", "workers", "floor", "admitted_workers",
          "requested_max", "effective_min", "memory_mib", "memory_source", "memory_floor_mib",
          "admitted_memory_mib", "build_cache_paths", "cold_build", "scheduler_revision", "lock_source",
          "blocked_on", "stage_id")


def project(entry, *, warm_builds=None, record_cold=False):
    """Omit the invoking environment, absolute source paths, command lines and process data."""
    row = {key: entry[key] for key in FIELDS if key in entry}
    if type(row.get("workers")) is int and row["workers"] > 0:
        row.setdefault("requested_max", row["workers"])
        row.setdefault("effective_min", minimum(row))
    # Running/finished entries already carry their admission-time `cold_build` decision verbatim.
    # For waiting entries, evaluate with the same warm-build list; omit when unreadable (None).
    if record_cold and row.get("state") not in ("running", "finished") and is_build_operation(row):
        cold = is_cold_build(row, warm_builds=warm_builds)
        if isinstance(cold, bool):
            row["cold_build"] = cold
    if entry.get("kind") == "request":
        admissions = []
        for spec in entry.get("admissions", []):
            projected = {key: spec[key] for key in FIELDS if key in spec}
            if type(projected.get("workers")) is int and projected["workers"] > 0:
                projected.setdefault("requested_max", projected["workers"])
                projected.setdefault("effective_min", minimum(projected))
            if record_cold and is_build_operation(projected):
                cold = is_cold_build(projected, warm_builds=warm_builds)
                if isinstance(cold, bool):
                    projected["cold_build"] = cold
            admissions.append(projected)
        row["admissions"] = admissions
        row["stages"] = [stage["name"] for stage in entry["plan"]["stages"]]
        row["go"] = [{"name": stage["name"], "key": stage_key(stage), "packages": stage["packages"]}
                     for stage in entry["plan"]["stages"] if stage["kind"] == "go"]
    return row


def project_assignment(entry):
    """Record only the assigned batch ticket, omitting any local directory path."""
    if not isinstance(entry, dict) or not isinstance(entry.get("ticket"), str) or not entry["ticket"]:
        raise ValueError("invalid assignment record")
    return {"ticket": entry["ticket"]}


def _sample_pressure(root=None, *, now=None, fallback_state=None):
    mem = host_memory_mib()
    io_state = None
    if root is not None:
        state_path = Path(root) / "io-pressure.json"
        if state_path.is_file():
            io_state = read_stored_io_state_path(state_path)
    if io_state is None:
        io_avg60 = read_io_some_avg60()
        if io_avg60 is not None or fallback_state is not None:
            sample_at = time.time() if now is None else float(now)
            io_state = advance_io_state(fallback_state, sample_at, io_avg60)
    if mem["available_mib"] is None and mem["total_mib"] is None and io_state is None:
        return None, fallback_state
    sample = {"available_memory_mib": mem["available_mib"], "memory_total_mib": mem["total_mib"]}
    if io_state is not None:
        sample["io_pressure_state"] = io_state
        if io_state.get("last_avg60") is not None:
            sample["io_some_avg60"] = io_state["last_avg60"]
    return sample, io_state


def observations(root, seconds, *, include_pressure=False, history_root=None):
    """Publish an initial snapshot, changes and a final boundary, including any paused intervals."""
    root = Path(root)
    warm_path = (Path(history_root) if history_root is not None else user_cache_base() / "verification") / WARM_BUILD_FILE
    start_mono = time.monotonic()
    until = start_mono + seconds
    previous = {}
    previous_assignments = {}
    stamps = {}
    last_pressure_mono = start_mono
    fallback_io_state = None
    first = True
    while True:
        current = {}
        current_assignments = {}
        warm_builds = read_warm_builds_path(warm_path) if include_pressure else None
        for path in root.glob("*"):
            is_assignment = path.name.endswith(".batch.json")
            if (path.suffix not in {".lease", ".resource"} and not is_assignment) or path.is_symlink():
                continue
            key = path.name
            target = current_assignments if is_assignment else current
            prev_target = previous_assignments if is_assignment else previous
            try:
                stamp = path.stat().st_mtime_ns
                if stamp != stamps.get(key):
                    raw = json.loads(path.read_bytes())
                    target[key] = (project_assignment(raw) if is_assignment
                                   else project(raw, warm_builds=warm_builds, record_cold=include_pressure))
                    stamps[key] = stamp
                elif key in prev_target:
                    target[key] = prev_target[key]
            except (FileNotFoundError, json.JSONDecodeError, ValueError):
                # A writer may still be replacing the contents of a held lease.
                if key in prev_target and path.exists():
                    target[key] = prev_target[key]
        current["paused"] = (root / "paused.json").exists()
        changes = {key: current.get(key) for key in sorted(current.keys() | previous.keys())
                   if current.get(key) != previous.get(key)}
        assignment_changes = {
            key: current_assignments.get(key)
            for key in sorted(current_assignments.keys() | previous_assignments.keys())
            if current_assignments.get(key) != previous_assignments.get(key)
        }
        now_mono = time.monotonic()
        remaining = until - now_mono
        pressure_due = include_pressure and (now_mono - last_pressure_mono) >= 10.0
        if first or changes or assignment_changes or pressure_due or remaining <= 0:
            now_wall = time.time()
            row = {"at": now_wall, "monotonic_delta": round(max(0.0, now_mono - start_mono), 6),
                   "changes": changes}
            if assignment_changes:
                row["assignments"] = assignment_changes
            if include_pressure:
                pressure, fallback_io_state = _sample_pressure(
                    root, now=now_wall, fallback_state=fallback_io_state,
                )
                if pressure is not None:
                    row["pressure"] = pressure
                    last_pressure_mono = now_mono
            yield row
        if remaining <= 0:
            return
        for key in (previous.keys() - current.keys()) | (previous_assignments.keys() - current_assignments.keys()):
            stamps.pop(key, None)
        previous, previous_assignments, first = current, current_assignments, False
        time.sleep(min(.1, remaining))


def record(seconds, *, history_root=None):
    default = f"/tmp/test-execution-{os.getuid()}"
    root = Path(os.environ.get("PW_TEST_EXECUTION_ROOT", default))
    cap = capacity()
    mem = host_memory_mib()
    is_dedicated = dedicated_host()
    state_path = root / "io-pressure.json"
    stored_io = read_stored_io_state_path(state_path) if state_path.is_file() else None
    header = {
        "version": 1,
        "capacity": cap,
        "batch_limit": batch_limit(),
        "platform": sys.platform,
        "dedicated": is_dedicated,
        "scheduler_revision": scheduler_revision(),
    }
    if stored_io is not None:
        header["io_pressure_state"] = stored_io
    if mem["total_mib"] is not None:
        header["memory_total_mib"] = mem["total_mib"]
    print(json.dumps(header), flush=True)
    for row in observations(root, seconds, include_pressure=True, history_root=history_root):
        print(json.dumps(row, separators=(",", ":")), flush=True)


def validate(row, *, admission=False):
    """Reject malformed scheduling facts before either checkout consumes them."""
    if not isinstance(row, dict) or type(row.get("workers")) is not int or row["workers"] <= 0:
        raise ValueError("expected positive worker count")
    for field in ("queued_at", "started_at", "estimate"):
        value = row.get(field)
        if value is not None and (type(value) not in (float, int) or not math.isfinite(value) or value < 0):
            raise ValueError(f"invalid {field}")
    for field in ("floor", "admitted_workers", "requested_max", "effective_min",
                  "memory_mib", "memory_floor_mib", "admitted_memory_mib"):
        if field in row and row[field] is not None and (type(row[field]) is not int or row[field] <= 0):
            raise ValueError(f"invalid {field}")
    for field in ("scheduler_revision", "lock_source", "blocked_on", "stage_id", "memory_source"):
        if field in row and row[field] is not None and not isinstance(row[field], str):
            raise ValueError(f"invalid {field}")
    for key in ("locks", "shared_locks", "members", "stages", "admissions", "build_cache_paths"):
        if key in row and not isinstance(row[key], list):
            raise ValueError(f"expected list for {key}")
    for key in ("locks", "shared_locks", "members", "stages", "build_cache_paths"):
        if any(not isinstance(item, str) for item in row.get(key, [])):
            raise ValueError(f"expected strings for {key}")
    if admission:
        if "locks" not in row:
            raise ValueError("missing admission locks")
        return
    if not all(isinstance(row.get(k), str) and row[k] for k in ("ticket", "state", "name")):
        raise ValueError("missing queue identity")
    if row.get("kind") in ("request", "batch", "invocation") and row.get("queued_at") is None:
        raise ValueError("missing arrival time")
    if row.get("kind") == "batch" and row.get("started_at") is None:
        raise ValueError("missing capture start")
    if row.get("kind") == "request" and not row.get("admissions"):
        raise ValueError("missing request admissions")
    for spec in row.get("admissions", []):
        validate(spec, admission=True)


def _validate_pressure(pressure):
    if not isinstance(pressure, dict):
        raise ValueError("expected pressure object")
    for key, value in pressure.items():
        if not isinstance(key, str):
            raise ValueError("invalid pressure key")
        if key == "io_pressure_state":
            if value is not None and not isinstance(value, dict):
                raise ValueError("invalid io_pressure_state")
            continue
        if value is not None and (type(value) not in (int, float) or not math.isfinite(value) or value < 0):
            raise ValueError(f"invalid pressure value for {key}")


def read_trace_full(lines):
    """Reconstruct trace header, lease/reservation lifetimes, and recorded pressure samples."""
    from collections import defaultdict
    events = defaultdict(list)
    pressure_samples = []
    first = last = None
    last_mono = None
    header = None
    for number, line in enumerate(lines, 1):
        try:
            row = json.loads(line)
            if not isinstance(row, dict):
                raise ValueError("expected a JSON object")
            if number == 1:
                cap = row.get("capacity")
                if row.get("version") != 1 or type(cap) is not int or cap < 1:
                    raise ValueError("invalid trace header")
                b_limit = row.get("batch_limit")
                if b_limit is not None and (type(b_limit) is not int or b_limit < 1):
                    raise ValueError("invalid batch_limit")
                mem_total = row.get("memory_total_mib")
                if mem_total is not None and (type(mem_total) is not int or mem_total < 0):
                    raise ValueError("invalid memory_total_mib")
                platform = row.get("platform")
                if platform is not None and (not isinstance(platform, str) or not platform):
                    raise ValueError("invalid platform")
                dedicated = row.get("dedicated")
                if dedicated is not None and type(dedicated) is not bool:
                    raise ValueError("invalid dedicated")
                header = {
                    "version": 1,
                    "capacity": cap,
                    "batch_limit": b_limit,
                    "memory_total_mib": mem_total,
                    "scheduler_revision": row.get("scheduler_revision"),
                }
                if platform is not None:
                    header["platform"] = platform
                if dedicated is not None:
                    header["dedicated"] = dedicated
                io_state = row.get("io_pressure_state")
                if io_state is not None:
                    if not isinstance(io_state, dict):
                        raise ValueError("invalid io_pressure_state")
                    header["io_pressure_state"] = io_state
                continue
            at = row["at"]
            if type(at) not in (int, float) or not math.isfinite(at) or last is not None and at < last:
                raise ValueError("times must be finite and nondecreasing")
            if "monotonic_delta" in row:
                mono = row["monotonic_delta"]
                if (type(mono) not in (int, float) or not math.isfinite(mono) or mono < 0
                        or (last_mono is not None and mono < last_mono)):
                    raise ValueError("monotonic_delta must be finite and nondecreasing")
                last_mono = mono
            if "pressure" in row and row["pressure"] is not None:
                _validate_pressure(row["pressure"])
                pressure_samples.append((at, dict(row["pressure"])))
            if first is None:
                first = at
            last = at
            if not isinstance(row["changes"], dict):
                raise ValueError("expected changes")
            for key, entry in row["changes"].items():
                if key == "paused":
                    if type(entry) is not bool:
                        raise ValueError("invalid pause state")
                elif entry is None:
                    if not events.get(key) or events[key][-1][1] is None:
                        raise ValueError("end without a start")
                else:
                    if events.get(key) and events[key][-1][1] is None:
                        raise ValueError("ticket reused after release")
                    validate(entry)
                    if key.endswith(".resource") and ("locks" not in entry or not isinstance(entry.get("batch"), str)):
                        raise ValueError("missing reservation details")
                    if key not in (entry["ticket"] + ".resource", entry["ticket"] + ".lease"):
                        raise ValueError("inconsistent ticket")
                events[key].append((at, entry))
            if "assignments" in row and row["assignments"] is not None:
                if not isinstance(row["assignments"], dict):
                    raise ValueError("expected assignments object")
                for key, entry in row["assignments"].items():
                    if not isinstance(key, str) or not key.endswith(".batch.json"):
                        raise ValueError("invalid assignment key")
                    if entry is None:
                        if not events.get(key) or events[key][-1][1] is None:
                            raise ValueError("assignment end without a start")
                    else:
                        if (not isinstance(entry, dict) or set(entry.keys()) != {"ticket"}
                                or not isinstance(entry.get("ticket"), str) or not entry["ticket"]):
                            raise ValueError("invalid assignment entry")
                    events[key].append((at, entry))
        except (ValueError, KeyError, TypeError) as error:
            raise ValueError(f"trace line {number}: {error}") from error
    if first is None or first == last:
        raise ValueError("expected at least two distinct sample times")
    return header, first, last, events, pressure_samples


def read_trace(lines):
    """Reconstruct observed lease and reservation lifetimes from incremental snapshots."""
    header, first, last, events, _ = read_trace_full(lines)
    return header["capacity"], first, last, events


def operations(events):
    """Include capture, queue-only blockers and workers released before a stage ends."""
    for key, rows in events.items():
        if key == "paused" or key.endswith(".batch.json"):
            continue
        arrival, first = rows[0]
        if key.endswith(".lease"):
            if first.get("kind") != "batch" or first.get("phase") != "capture":
                continue
            finish = next((time for time, row in rows if not row or row.get("phase") != "capture"), None)
            yield dict(first, batch=first["ticket"], name="Source capture", workers=1, locks=["snapshot"],
                       arrival=first["queued_at"], actual=first["started_at"], end=finish, releases=[])
            continue
        running = [row for _, row in rows if row and row["state"] == "running"]
        launch = running[0] if running else {}
        actual = launch.get("started_at")
        if running and actual is None:
            raise ValueError("running reservation without a start")
        occupied = launch.get("admitted_workers", launch.get("workers", first["workers"]))
        releases = []
        for sampled, row in rows:
            if row and row["state"] == "running" and row["workers"] < occupied:
                releases.append((sampled - actual, row["workers"]))
                occupied = row["workers"]
        # A reservation ticket begins with its creation time in nanoseconds.
        created = first["ticket"].partition("-")[0]
        if created.isdigit():
            arrival = min(arrival, int(created) / 1e9)
        finish = rows[-1][0] if rows[-1][1] is None else None
        yield dict(first, arrival=arrival, actual=actual, end=finish, releases=releases,
                   workers=launch.get("admitted_workers", first["workers"]) if first["state"] == "running"
                   else first["workers"])
