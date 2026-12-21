"""Record changes at the queue boundary without taking leases or running stale-entry recovery."""

import json
import math
import os
from pathlib import Path
import time

from verification_plan import stage_key
from verification_resources import capacity


FIELDS = ("ticket", "name", "kind", "batch", "members", "phase", "state", "order", "queued_at",
          "started_at", "estimate", "locks", "shared_locks", "workers", "floor", "admitted_workers")


def project(entry):
    """Omit the invoking environment, absolute source paths, command lines and process data."""
    row = {key: entry[key] for key in FIELDS if key in entry}
    if entry.get("kind") == "request":
        row["admissions"] = [{key: spec[key] for key in FIELDS if key in spec}
                             for spec in entry.get("admissions", [])]
        row["stages"] = [stage["name"] for stage in entry["plan"]["stages"]]
        row["go"] = [{"name": stage["name"], "key": stage_key(stage), "packages": stage["packages"]}
                     for stage in entry["plan"]["stages"] if stage["kind"] == "go"]
    return row


def observations(root, seconds):
    """Publish an initial snapshot, changes and a final boundary, including any paused intervals."""
    until = time.monotonic() + seconds
    previous = {}
    stamps = {}
    first = True
    while True:
        current = {}
        for path in root.glob("*"):
            if path.suffix not in {".lease", ".resource"} or path.is_symlink():
                continue
            key = path.name
            try:
                stamp = path.stat().st_mtime_ns
                if stamp != stamps.get(key):
                    current[key] = project(json.loads(path.read_bytes()))
                    stamps[key] = stamp
                elif key in previous:
                    current[key] = previous[key]
            except (FileNotFoundError, json.JSONDecodeError):
                # A writer may still be replacing the contents of a held lease.
                if key in previous and path.exists():
                    current[key] = previous[key]
        current["paused"] = (root / "paused.json").exists()
        changes = {key: current.get(key) for key in sorted(current.keys() | previous.keys())
                   if current.get(key) != previous.get(key)}
        remaining = until - time.monotonic()
        if first or changes or remaining <= 0:
            yield {"at": time.time(), "changes": changes}
        if remaining <= 0:
            return
        for key in previous.keys() - current.keys():
            stamps.pop(key, None)
        previous, first = current, False
        time.sleep(min(.1, remaining))


def record(seconds):
    default = f"/tmp/test-execution-{os.getuid()}"
    root = Path(os.environ.get("PW_TEST_EXECUTION_ROOT", default))
    print(json.dumps({"version": 1, "capacity": capacity()}), flush=True)
    for row in observations(root, seconds):
        print(json.dumps(row, separators=(",", ":")), flush=True)


def validate(row, *, admission=False):
    """Reject malformed scheduling facts before either checkout consumes them."""
    if not isinstance(row, dict) or type(row.get("workers")) is not int or row["workers"] <= 0:
        raise ValueError("expected positive worker count")
    for field in ("queued_at", "started_at", "estimate"):
        value = row.get(field)
        if value is not None and (type(value) not in (float, int) or not math.isfinite(value) or value < 0):
            raise ValueError(f"invalid {field}")
    for field in ("floor", "admitted_workers"):
        if field in row and (type(row[field]) is not int or row[field] <= 0):
            raise ValueError(f"invalid {field}")
    for key in ("locks", "shared_locks", "members", "stages", "admissions"):
        if key in row and not isinstance(row[key], list):
            raise ValueError(f"expected list for {key}")
    for key in ("locks", "shared_locks", "members", "stages"):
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


def read_trace(lines):
    """Reconstruct observed lease and reservation lifetimes from incremental snapshots."""
    from collections import defaultdict
    events = defaultdict(list)
    first = last = None
    capacity = None
    for number, line in enumerate(lines, 1):
        try:
            row = json.loads(line)
            if not isinstance(row, dict):
                raise ValueError("expected a JSON object")
            if number == 1:
                capacity = row.get("capacity")
                if row.get("version") != 1 or type(capacity) is not int or capacity < 1:
                    raise ValueError("invalid trace header")
                continue
            at = row["at"]
            if type(at) not in (int, float) or not math.isfinite(at) or last is not None and at < last:
                raise ValueError("times must be finite and nondecreasing")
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
        except (ValueError, KeyError, TypeError) as error:
            raise ValueError(f"trace line {number}: {error}") from error
    if first is None or first == last:
        raise ValueError("expected at least two distinct sample times")
    return capacity, first, last, events


def operations(events):
    """Include capture, queue-only blockers and workers released before a stage ends."""
    for key, rows in events.items():
        if key == "paused":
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
