"""Unified host-local admission decisions shared by execution, status, and trace replay.

Request lifecycle sources of truth:
- waiting: active flock'd `<request>.lease` (`kind="request"`, `state="queued"`) with no `<request>.batch.json`;
  derived by `decide_request()` and `verification_advisories.waiting_requests()`.
- running: `<request>.batch.json` pointing to a live flock'd `<batch>.lease` (`phase="capture"|"execution"`)
  plus live flock'd `<stage>.resource` files; derived by `decide_request()` and `decide_operation()`.
- lost: OS kernel releases the flock on `<batch>.lease` or `<stage>.resource` before terminal settlement;
  derived by `Queue.entries()` -> `recover_abandoned()`, `verification_resources.entries()`, and `subscribe()`.
- done: sealed `<request>.json` receipt (and `finished.json`) in the batch directory with `<request>.lease`
  released; derived by `subscribe()`, `verification_jobs`, and `comparison.py`.
"""

import inspect
import os
from pathlib import Path
import time

import verification_resources as resources
from verification_lifecycle.grants import allocated, minimum, phase_spec
from verification_lifecycle.thinmint import scheduler_revision

MAX_REQUESTS = 32
DEFAULT_MAX_ACTIVE_BATCHES = 8


def _explain_block(candidate, records, now=None, *, capacity_limit=None):
    fn = resources.explain_block
    if capacity_limit is not None and "capacity_limit" in inspect.signature(fn).parameters:
        return fn(candidate, records, now, capacity_limit=capacity_limit)
    return fn(candidate, records, now)


def _cgroup_memory_limit_bytes():
    """Return a finite Linux cgroup memory limit in bytes, or None when unbounded/unavailable."""
    for path_text in ("/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"):
        path = Path(path_text)
        try:
            raw = path.read_text(encoding="utf-8").strip()
        except OSError:
            continue
        if not raw or raw == "max" or not raw.isdigit():
            continue
        value = int(raw)
        # cgroup v1 reports values near 2^63 when effectively unlimited.
        if 0 < value < (1 << 60):
            return value
    return None


def host_memory_mib():
    """Read physical/enclosing memory totals and available memory in MiB without raising."""
    total_bytes = None
    available_bytes = None
    meminfo = Path("/proc/meminfo")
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
    cgroup_limit = _cgroup_memory_limit_bytes()
    if cgroup_limit is not None:
        total_bytes = cgroup_limit if total_bytes is None else min(total_bytes, cgroup_limit)
        if available_bytes is not None:
            available_bytes = min(available_bytes, total_bytes)
    return {
        "total_mib": total_bytes // (1 << 20) if total_bytes is not None else None,
        "available_mib": available_bytes // (1 << 20) if available_bytes is not None else None,
    }


def batch_limit(capacity_limit=None, *, pressure=None):
    """Return the active batch ceiling for one admission decision."""
    _ = (capacity_limit, pressure)
    return DEFAULT_MAX_ACTIVE_BATCHES


def serial_phase_admission(spec):
    """Return a single-worker admission spec for a proven serial preparation or finalization phase."""
    return phase_spec(spec, serial=True)


def effective_operation_resources(operation):
    """Return effective floor, requested maximum, and active grant for one operation."""
    requested_max = operation.get("requested_max", operation.get("workers"))
    return {
        "requested_max": requested_max,
        "effective_min": minimum(operation) if operation.get("workers") is not None else None,
        "current_grant": operation.get("workers") if operation.get("state") == "running" else None,
    }


def normalize_admission(spec):
    """Return a normalized admission view with explicit floor and requested maximum."""
    workers = spec["workers"]
    requested_max = spec.get("requested_max", workers)
    normalized = {
        "locks": list(spec.get("locks", ())),
        "shared_locks": list(spec.get("shared_locks", ())),
        "workers": workers,
        "requested_max": requested_max,
        "effective_min": minimum(spec),
    }
    if "floor" in spec:
        normalized["floor"] = spec["floor"]
    if "estimate" in spec:
        normalized["estimate"] = spec["estimate"]
    return normalized


def request_admissions_list(entry):
    if entry.get("admissions"):
        return entry["admissions"]
    if entry.get("admission"):
        return [entry["admission"]]
    return []


def request_waiting_admissions(entry):
    return [{**spec, "ticket": entry["ticket"], "name": entry["name"], "state": "queued",
             "order": resources.order_of(entry)}
            for spec in request_admissions_list(entry)]


def admission_block(entry, records, *, capacity_limit=None, now=None):
    """A request can make progress once any of its stages could start; the detail explains its first wait."""
    waiting = request_waiting_admissions(entry)
    if not waiting:
        return None
    details = [_explain_block({**spec, "ticket": "~"}, records, now, capacity_limit=capacity_limit)
               for spec in waiting]
    return None if None in details else details[0]


def plan_batch_prefix(entries, operations, *, capacity_limit=None, batch_ceiling=None, pressure=None, now=None):
    """Batch membership is fixed before source capture. Invocations use their own reservations."""
    limit = resources.capacity() if capacity_limit is None else capacity_limit
    max_batches = batch_limit(limit, pressure=pressure) if batch_ceiling is None else batch_ceiling
    running = [e for e in entries if e.get("state") == "running" and e.get("kind") == "batch"]
    if len(running) >= max_batches:
        return []
    assigned = {member for entry in running for member in entry.get("members", [])}
    requests = [e for e in entries if e.get("kind") == "request" and e.get("state") != "running"
                and e["ticket"] not in assigned]
    older = []
    for start, candidate in enumerate(requests):
        if admission_block(candidate, [*older, *operations], capacity_limit=limit, now=now) is None:
            break
        older.extend(request_waiting_admissions(candidate))
    else:
        return []
    first = requests[start]
    members = []
    for entry in requests[start:start + MAX_REQUESTS]:
        if entry.get("compatibility") != first.get("compatibility"):
            break
        members.append(entry)
    return members


def capture_request_spec(entry):
    return {"ticket": "~", "locks": ["snapshot"], "workers": 1, "order": resources.order_of(entry)}


def can_start_capture(members, operations, *, capacity_limit=None, now=None):
    """Return True when the batch leader's source capture can start immediately."""
    if not members:
        return False
    limit = resources.capacity() if capacity_limit is None else capacity_limit
    return _explain_block(capture_request_spec(members[0]), operations, now, capacity_limit=limit) is None


def can_start_batch(entries, operations, ticket, *, paused=False, capacity_limit=None,
                    batch_ceiling=None, pressure=None, now=None):
    """Return the batch prefix to launch when `ticket` is the eligible leader and capture is unblocked."""
    if paused:
        return []
    limit = resources.capacity() if capacity_limit is None else capacity_limit
    members = plan_batch_prefix(entries, operations, capacity_limit=limit,
                                batch_ceiling=batch_ceiling, pressure=pressure, now=now)
    if not members or members[0]["ticket"] != ticket:
        return []
    if not can_start_capture(members, operations, capacity_limit=limit, now=now):
        return []
    return members


def host_snapshot(entries, operations, *, paused=False, capacity_limit=None, batch_ceiling=None,
                  memory=None, pressure=None, now=None, monotonic=None, revision=None):
    """Capture one consistent host-level resource and backlog snapshot for admission and status."""
    limit = resources.capacity() if capacity_limit is None else capacity_limit
    max_batches = batch_limit(limit, pressure=pressure) if batch_ceiling is None else batch_ceiling
    reserved = sum(op["workers"] for op in operations if op.get("state") == "running")
    active = [e for e in entries if e.get("state") == "running" and e.get("kind") == "batch"]
    assigned = {member for entry in active for member in entry.get("members", [])}
    queued_requests = [e for e in entries if e.get("kind") == "request" and e.get("state") == "queued"
                       and e["ticket"] not in assigned]
    queued_stages = [op for op in operations if op.get("state") == "queued"]
    mem = host_memory_mib() if memory is None else memory
    avail_mem = mem.get("available_mib")
    if pressure and pressure.get("available_memory_mib") is not None:
        avail_mem = pressure["available_memory_mib"]
    return {
        "sampled_at": time.time() if now is None else now,
        "sampled_monotonic": time.monotonic() if monotonic is None else monotonic,
        "scheduler_revision": scheduler_revision() if revision is None else revision,
        "paused": bool(paused),
        "workers": limit,
        "reserved_workers": reserved,
        "available_workers": max(0, limit - reserved),
        "memory_total_mib": mem.get("total_mib"),
        "available_memory_mib": avail_mem,
        "active_batches": len(active),
        "batch_limit": max_batches,
        "queued_requests": len(queued_requests),
        "queued_stages": len(queued_stages),
    }


def _decision_base(snapshot, *, effective_min, requested_max, current_grant):
    return {
        "effective_min": effective_min,
        "requested_max": requested_max,
        "current_grant": current_grant,
        "available_workers": snapshot["available_workers"],
        "available_memory_mib": snapshot["available_memory_mib"],
        "active_batches": snapshot["active_batches"],
        "batch_limit": snapshot["batch_limit"],
        "sampled_at": snapshot["sampled_at"],
        "scheduler_revision": snapshot["scheduler_revision"],
    }


def decide_operation(candidate, operations, *, capacity_limit=None, paused=None, snapshot=None, now=None):
    """Evaluate admission for one stage or invocation reservation at a frozen instant."""
    limit = ((snapshot["workers"] if snapshot is not None else resources.capacity())
             if capacity_limit is None else capacity_limit)
    is_paused = (snapshot["paused"] if snapshot is not None else False) if paused is None else bool(paused)
    snap = snapshot or host_snapshot([], operations, paused=is_paused, capacity_limit=limit, now=now)
    op_resources = effective_operation_resources(candidate)
    base = _decision_base(snap, **op_resources)
    if candidate.get("state") == "running":
        return {"admission_state": "running", "planned_grant": candidate.get("workers"),
                "first_blocker": None, **base}
    if is_paused:
        return {"admission_state": "paused", "planned_grant": None,
                "first_blocker": {"kind": "paused", "reason": "paused"}, **base}
    planned = allocated(candidate, operations, limit)
    blocker = _explain_block(candidate, operations, snap["sampled_at"], capacity_limit=limit)
    if blocker is not None:
        return {"admission_state": "blocked", "planned_grant": None, "first_blocker": blocker, **base}
    return {"admission_state": "admissible", "planned_grant": planned["workers"], "first_blocker": None, **base}


def _request_bounds(entry):
    normalized = [normalize_admission(spec) for spec in request_admissions_list(entry)]
    if not normalized:
        workers = entry.get("workers")
        return workers, workers, normalized
    effective_min = min(spec["effective_min"] for spec in normalized)
    requested_max = max(spec["requested_max"] for spec in normalized)
    return effective_min, requested_max, normalized


def decide_request(entry, entries, operations, *, paused=False, capacity_limit=None, batch_ceiling=None,
                   pressure=None, snapshot=None, now=None, assigned_batch=None):
    """Evaluate admission for one submitted request using the same path as execution and replay."""
    limit = ((snapshot["workers"] if snapshot is not None else resources.capacity())
             if capacity_limit is None else capacity_limit)
    snap = snapshot or host_snapshot(entries, operations, paused=paused, capacity_limit=limit,
                                     batch_ceiling=batch_ceiling, pressure=pressure, now=now)
    effective_min, requested_max, normalized = _request_bounds(entry)
    active = [e for e in entries if e.get("state") == "running" and e.get("kind") == "batch"]
    active_by_ticket = {e["ticket"]: e for e in active}
    assigned_map = {member: e["ticket"] for e in active for member in e.get("members", [])}
    batch_ticket = None
    if isinstance(assigned_batch, dict):
        batch_ticket = assigned_batch.get("ticket")
    elif isinstance(assigned_batch, str):
        batch_ticket = assigned_batch
    if batch_ticket is None:
        batch_ticket = assigned_map.get(entry["ticket"])

    if batch_ticket is not None:
        batch_entry = active_by_ticket.get(batch_ticket)
        batch_ops = [op for op in operations if op.get("batch") == batch_ticket]
        running_ops = [op for op in batch_ops if op.get("state") == "running"]
        current_grant = sum(op.get("workers", 0) for op in running_ops) if running_ops else None
        base = _decision_base(snap, effective_min=effective_min, requested_max=requested_max,
                              current_grant=current_grant)
        if batch_entry is not None and batch_entry.get("phase") == "capture":
            return {"admission_state": "capturing", "admissions": normalized,
                    "batch_ticket": batch_ticket, "first_blocker": None, **base}
        first_blocker = None
        for op in batch_ops:
            if op.get("state") == "queued":
                first_blocker = _explain_block(op, operations, snap["sampled_at"], capacity_limit=limit)
                if first_blocker is not None:
                    break
        return {"admission_state": "sharing", "admissions": normalized,
                "batch_ticket": batch_ticket, "first_blocker": first_blocker, **base}

    base = _decision_base(snap, effective_min=effective_min, requested_max=requested_max,
                          current_grant=entry.get("workers") if entry.get("state") == "running" else None)
    if entry.get("state") == "running":
        return {"admission_state": "running", "admissions": normalized, "first_blocker": None, **base}
    if paused or snap["paused"]:
        return {"admission_state": "paused", "admissions": normalized,
                "first_blocker": {"kind": "paused", "reason": "paused"}, **base}
    if len(active) >= snap["batch_limit"]:
        blocker = {"kind": "batch_limit", "reason": "active batch limit",
                   "active_batches": len(active), "batch_limit": snap["batch_limit"]}
        return {"admission_state": "blocked", "admissions": normalized, "first_blocker": blocker, **base}

    eligible = plan_batch_prefix(entries, operations, capacity_limit=limit,
                                 batch_ceiling=snap["batch_limit"], pressure=pressure, now=snap["sampled_at"])
    eligible_tickets = {item["ticket"] for item in eligible}
    waiting = [e for e in entries if e.get("state") == "queued" and e.get("kind") == "request"
               and e["ticket"] not in assigned_map]
    if entry["ticket"] not in eligible_tickets:
        earlier = []
        for item in waiting:
            if item["ticket"] == entry["ticket"]:
                break
            earlier.append(item)
        older = [spec for run in earlier for spec in request_waiting_admissions(run)]
        blocker = admission_block(entry, [*older, *operations], capacity_limit=limit, now=snap["sampled_at"])
        if blocker is None and earlier:
            first_earlier = earlier[0]
            blocker = {
                "kind": "earlier_request",
                "reason": f"earlier request: {first_earlier['name']} ({first_earlier['ticket']})",
                "blocking_ticket": first_earlier["ticket"],
                "earlier_operation": {"ticket": first_earlier["ticket"], "name": first_earlier["name"]},
            }
        return {"admission_state": "blocked", "admissions": normalized, "first_blocker": blocker, **base}

    capture_blocker = _explain_block(capture_request_spec(eligible[0]), operations,
                                     snap["sampled_at"], capacity_limit=limit)
    if capture_blocker is not None:
        if capture_blocker.get("relevant_lock") == "snapshot":
            capture_blocker = {**capture_blocker, "kind": "capture_lock"}
        return {"admission_state": "blocked", "admissions": normalized,
                "first_blocker": capture_blocker, **base}
    return {"admission_state": "admissible", "admissions": normalized, "first_blocker": None, **base}
