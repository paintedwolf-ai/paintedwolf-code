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

Resource and memory sources of truth:
- CPU worker capacity: `verification_resources.host_capacity()` (`PW_TEST_CAPACITY` / `PW_TEST_HOST`).
- Physical RAM, enclosing cgroup limit, system reserve, and live available memory: `verification_lifecycle.memory.host_memory_mib()`.
- Per-operation memory charge (`max(2 GiB * workers, floor, observed p95 * 1.25)`):
  `verification_lifecycle.memory.operation_memory_charge()`, persisted on `<stage>.resource` (`memory_mib`,
  `memory_source`, `memory_floor_mib`) and carried into nested children via `PW_TEST_RESOURCE_FD`.
- Observed process-tree RSS peaks: `queue.history / "memory-peaks.json"` via `verification_history`.
- Admission decisions (CPU + memory + locks + fairness + batch ceiling): this module (`choose_grant()`,
  `check_schedulable()`, `decide_operation()`, `decide_request()`, `plan_batch_prefix()`, `can_start_capture()`).
"""

import time

import verification_resources as resources
from verification_lifecycle.grants import minimum, phase_spec
from verification_lifecycle.io_pressure import (
    DEFAULT_MAX_ACTIVE_BATCHES,
    advance_io_state,
    compute_batch_limit,
    evaluate_stored_io_state,
    initial_io_state,
    is_cold_build,
    is_disk_heavy,
)
from verification_lifecycle.memory import (
    attribute_running_rss,
    host_memory_mib,
    is_unclassifiable_legacy,
    memory_budget_mib,
    operation_measured_peak_mib,
    operation_memory_charge,
    system_reserve_mib,
)
from verification_lifecycle.thinmint import scheduler_revision

MAX_REQUESTS = 32


def io_context(*, io_state=None, pressure=None, dedicated=None, platform_name=None, now=None):
    """Build one consistent IO pressure state for a frozen admission decision."""
    is_dedicated = resources.dedicated_host() if dedicated is None else bool(dedicated)
    if is_dedicated:
        return evaluate_stored_io_state(initial_io_state(), now=0.0, platform_name=platform_name, dedicated=True)
    if isinstance(io_state, dict):
        return dict(io_state)
    if isinstance(pressure, dict):
        if isinstance(pressure.get("io_pressure_state"), dict):
            state = pressure["io_pressure_state"]
            if "expansion_allowed" in state:
                return dict(state)
            at = time.time() if now is None else float(now)
            return evaluate_stored_io_state(
                state, now=at, platform_name=platform_name, dedicated=False,
            )
        if "io_some_avg60" in pressure:
            at = time.time() if now is None else float(now)
            state = advance_io_state(initial_io_state(), at, pressure["io_some_avg60"])
            return evaluate_stored_io_state(
                state, now=at, platform_name=platform_name, dedicated=False,
            )
    return evaluate_stored_io_state(initial_io_state(), now=0.0, platform_name=platform_name, dedicated=False)


def batch_limit(capacity_limit=None, *, io_state=None, pressure=None, dedicated=None,
                platform_name=None, now=None):
    """Return the active batch ceiling for one admission decision."""
    limit = resources.capacity() if capacity_limit is None else capacity_limit
    is_dedicated = resources.dedicated_host() if dedicated is None else bool(dedicated)
    resolved_io = (
        io_state if isinstance(io_state, dict)
        else io_context(pressure=pressure, dedicated=is_dedicated, platform_name=platform_name, now=now)
    )
    return compute_batch_limit(
        limit, io_state=resolved_io, dedicated=is_dedicated, platform_name=platform_name,
    )


def serial_phase_admission(spec):
    """Return a single-worker admission spec for a proven serial preparation or finalization phase."""
    return phase_spec(spec, serial=True)


def ran_at_full_width(entry):
    """Return True when a reservation was not narrowed below its requested maximum width."""
    requested = entry.get("requested_max")
    admitted = entry.get("admitted_workers")
    if requested is None or admitted is None:
        return True
    return admitted >= requested


def memory_context(memory=None, *, pressure=None, dedicated=None, operations=None, now=None):
    """Build one consistent memory accounting view for a frozen admission decision."""
    is_dedicated = resources.dedicated_host() if dedicated is None else bool(dedicated)
    if is_dedicated:
        return {
            "enforced": False,
            "total_mib": None,
            "available_mib": None,
            "reserve_mib": None,
            "budget_mib": None,
            "critical_pressure": False,
            "operation_rss_mib": None,
        }
    mem = host_memory_mib() if memory is None else dict(memory)
    total_mib = mem.get("total_mib")
    available_mib = mem.get("available_mib")
    critical = bool(mem.get("critical_pressure", False))
    rss_specified = "operation_rss_mib" in mem
    operation_rss = mem.get("operation_rss_mib") if rss_specified else None
    if pressure:
        if pressure.get("memory_total_mib") is not None:
            total_mib = pressure["memory_total_mib"]
        if pressure.get("available_memory_mib") is not None:
            available_mib = pressure["available_memory_mib"]
        if pressure.get("memory_pressure_critical") is not None:
            critical = bool(pressure["memory_pressure_critical"])
        if "operation_rss_mib" in pressure:
            rss_specified = True
            operation_rss = pressure["operation_rss_mib"]
    if not rss_specified and operations is not None:
        operation_rss = attribute_running_rss(operations, now=now)
    reserve_mib = system_reserve_mib(total_mib)
    budget_mib = memory_budget_mib(total_mib)
    return {
        "enforced": True,
        "total_mib": total_mib,
        "available_mib": available_mib,
        "reserve_mib": reserve_mib,
        "budget_mib": budget_mib,
        "critical_pressure": critical,
        "operation_rss_mib": operation_rss,
    }


def memory_context_with_rss(base_ctx, operations, *, now=None):
    """Attach runner-recorded RSS for `operations` onto a pre-sampled `mem_ctx` without host probes."""
    if not base_ctx["enforced"] or base_ctx.get("operation_rss_mib") is not None:
        return base_ctx
    return {**base_ctx, "operation_rss_mib": attribute_running_rss(operations, now=now)}


def effective_operation_resources(operation, *, memory_history=None, total_mib=None):
    """Return effective floor, requested maximum, active grant, and memory charge for one operation."""
    requested_max = operation.get("requested_max", operation.get("workers"))
    workers = operation.get("workers")
    charge_mib = None
    charge_source = operation.get("memory_source")
    if type(workers) is int and workers >= 1:
        charge_mib, charge_source = operation_memory_charge(
            operation, memory_history=memory_history, total_mib=total_mib,
        )
    return {
        "requested_max": requested_max,
        "effective_min": minimum(operation) if workers is not None else None,
        "current_grant": workers if operation.get("state") == "running" else None,
        "memory_mib": charge_mib,
        "memory_source": charge_source,
    }


def normalize_admission(spec, *, memory_history=None, total_mib=None):
    """Return a normalized admission view with explicit floor, requested maximum, and memory charge."""
    workers = spec["workers"]
    requested_max = spec.get("requested_max", workers)
    charge_mib, charge_source = operation_memory_charge(
        spec, workers, memory_history=memory_history, total_mib=total_mib,
    )
    normalized = {
        "locks": list(spec.get("locks", ())),
        "shared_locks": list(spec.get("shared_locks", ())),
        "workers": workers,
        "requested_max": requested_max,
        "effective_min": minimum(spec),
        "memory_mib": charge_mib,
        "memory_source": charge_source,
    }
    if "name" in spec:
        normalized["name"] = spec["name"]
    if "floor" in spec:
        normalized["floor"] = spec["floor"]
    if "memory_floor_mib" in spec:
        normalized["memory_floor_mib"] = spec["memory_floor_mib"]
    if spec.get("build_cache_paths"):
        normalized["build_cache_paths"] = list(spec["build_cache_paths"])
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
    return [{**spec, "ticket": entry["ticket"], "name": spec.get("name") or entry["name"],
             "state": "queued", "order": resources.order_of(entry)}
            for spec in request_admissions_list(entry)]


def _capped_memory_charge(entry, width, budget_mib, memory_history, *, total_mib=None):
    """Return (ledger_charge_mib, charge_source, fixed_charge_mib) with observed peaks capped at budget."""
    charge_mib, charge_source = operation_memory_charge(
        entry, width, memory_history=memory_history, total_mib=total_mib,
    )
    if charge_source != "observed_peak" or budget_mib is None:
        return charge_mib, charge_source, charge_mib
    fixed_charge, _ = operation_memory_charge(entry, width, memory_history=None)
    if fixed_charge <= budget_mib:
        return min(charge_mib, budget_mib), charge_source, fixed_charge
    return charge_mib, charge_source, fixed_charge


def operation_paused(operation, paused, entries=None):
    """A queue pause holds standalone invocations and new batches, not stages of an already-running batch."""
    if not paused:
        return False
    if entries is None:
        return True
    batch_ticket = operation.get("batch")
    if batch_ticket is None:
        return True
    for entry in entries:
        if entry.get("ticket") == batch_ticket:
            return entry.get("kind") != "batch"
    return True


def schedulable_widths(candidate, *, capacity_limit=None, mem_ctx=None):
    """Return all permitted widths (largest to smallest) whose fixed charge fits this host."""
    limit = resources.capacity() if capacity_limit is None else capacity_limit
    min_w = minimum(candidate)
    max_w = candidate["workers"]
    if min_w > limit:
        return []
    upper = min(max_w, limit)
    if mem_ctx is None or not mem_ctx["enforced"] or mem_ctx["budget_mib"] is None:
        return list(range(upper, min_w - 1, -1))
    budget = mem_ctx["budget_mib"]
    return [
        width for width in range(upper, min_w - 1, -1)
        if operation_memory_charge(candidate, width, memory_history=None)[0] <= budget
    ]


def check_schedulable(candidate, *, capacity_limit=None, memory=None, pressure=None,
                      dedicated=None, mem_ctx=None):
    """Return a permanent unschedulable blocker if no eligible width fits even alone, else None.
    Permanent unschedulability depends only on fixed width, fixed floors, and host budget —
    never on observed peak history, which can only force an operation to run alone."""
    limit = resources.capacity() if capacity_limit is None else capacity_limit
    ctx = mem_ctx if mem_ctx is not None else memory_context(
        memory=memory, pressure=pressure, dedicated=dedicated,
    )
    min_w = minimum(candidate)
    if min_w > limit:
        min_charge, min_source = operation_memory_charge(candidate, min_w, memory_history=None)
        return {
            "kind": "unschedulable",
            "permanent": True,
            "reason": f"requires at least {min_w} workers (host capacity {limit})",
            "required_workers": min_w,
            "host_workers": limit,
            "required_memory_mib": min_charge,
            "memory_source": min_source,
        }
    if schedulable_widths(candidate, capacity_limit=limit, mem_ctx=ctx):
        return None
    budget = ctx["budget_mib"]
    smallest_charge, smallest_source = operation_memory_charge(candidate, min_w, memory_history=None)
    return {
        "kind": "unschedulable",
        "permanent": True,
        "reason": (f"requires {smallest_charge} MiB memory at width {min_w} "
                   f"(budget {budget} MiB on {ctx['total_mib']} MiB host)"),
        "required_workers": min_w,
        "host_workers": limit,
        "required_memory_mib": smallest_charge,
        "memory_source": smallest_source,
        "memory_budget_mib": budget,
        "memory_total_mib": ctx["total_mib"],
        "system_reserve_mib": ctx["reserve_mib"],
    }


def check_memory_fit(cand_charge_mib, cand_source, running, mem_ctx, *, memory_history=None,
                     live_charge_mib=None, measured_peak_mib=None):
    """Enforce static ledger, live attributable available memory, OS critical pressure, and legacy safety."""
    if not mem_ctx["enforced"]:
        return None
    for op in running:
        if is_unclassifiable_legacy(op):
            return {
                "kind": "memory",
                "memory_reason": "legacy_unclassifiable",
                "reason": f"unclassifiable legacy operation: {op.get('name') or op.get('ticket')}",
                "blocking_ticket": op.get("ticket"),
                "required_memory_mib": cand_charge_mib,
                "memory_source": cand_source,
            }
    total_mib = mem_ctx.get("total_mib")
    running_charges = [
        (op, operation_memory_charge(op, memory_history=memory_history, total_mib=total_mib)[0])
        for op in running
    ]
    charged_mib = sum(charge for _, charge in running_charges)
    budget = mem_ctx["budget_mib"]
    if budget is not None and charged_mib + cand_charge_mib > budget:
        return {
            "kind": "memory",
            "memory_reason": "budget",
            "reason": f"memory budget ({charged_mib + cand_charge_mib} MiB > {budget} MiB)",
            "required_memory_mib": cand_charge_mib,
            "memory_source": cand_source,
            "charged_memory_mib": charged_mib,
            "memory_budget_mib": budget,
            "free_memory_mib": max(0, budget - charged_mib),
        }
    rss_map = mem_ctx.get("operation_rss_mib")
    attribution_valid = (
        rss_map is not None
        and all(op.get("ticket") in rss_map and rss_map[op["ticket"]] is not None for op in running)
    )
    available_mib = mem_ctx.get("available_mib")
    reserve_mib = mem_ctx.get("reserve_mib")
    if not running:
        if measured_peak_mib is not None:
            # Summed process-tree RSS can double-count shared pages above host memory; cap at budget so
            # a measured peak forces a stage to run alone rather than making it permanently impossible.
            effective_peak = min(measured_peak_mib, budget) if budget is not None else measured_peak_mib
            if available_mib is not None and available_mib < effective_peak:
                return {
                    "kind": "memory",
                    "memory_reason": "available_memory",
                    "reason": (f"available memory ({available_mib} MiB < "
                               f"{effective_peak} MiB measured peak)"),
                    "required_memory_mib": effective_peak,
                    "measured_peak_mib": effective_peak,
                    "memory_source": cand_source,
                    "available_memory_mib": available_mib,
                    "unconsumed_memory_mib": 0,
                    "system_reserve_mib": reserve_mib,
                    "projected_available_mib": available_mib - effective_peak,
                }
        live_demand = cand_charge_mib if live_charge_mib is None else live_charge_mib
        # Budget already sets aside the system reserve and available_mib already excludes non-queue usage,
        # so an operation running alone only needs available_mib >= live_demand.
        if available_mib is not None and available_mib < live_demand:
            return {
                "kind": "memory",
                "memory_reason": "available_memory",
                "reason": (f"available memory ({available_mib} MiB free < "
                           f"{live_demand} MiB required)"),
                "required_memory_mib": live_demand,
                "memory_source": cand_source,
                "available_memory_mib": available_mib,
                "unconsumed_memory_mib": 0,
                "system_reserve_mib": reserve_mib,
                "projected_available_mib": available_mib - live_demand,
            }
        if available_mib is None and mem_ctx.get("critical_pressure"):
            return {
                "kind": "memory",
                "memory_reason": "os_critical_pressure",
                "reason": "critical OS memory pressure",
                "required_memory_mib": cand_charge_mib,
                "memory_source": cand_source,
            }
        return None
    if attribution_valid and available_mib is not None and reserve_mib is not None:
        unconsumed_mib = sum(max(0, charge - rss_map[op["ticket"]]) for op, charge in running_charges)
        live_demand = cand_charge_mib if live_charge_mib is None else live_charge_mib
        projected_available = available_mib - unconsumed_mib - live_demand
        if projected_available < reserve_mib:
            return {
                "kind": "memory",
                "memory_reason": "available_memory",
                "reason": (f"available memory ({projected_available} MiB projected < "
                           f"{reserve_mib} MiB system reserve)"),
                "required_memory_mib": live_demand,
                "memory_source": cand_source,
                "available_memory_mib": available_mib,
                "unconsumed_memory_mib": unconsumed_mib,
                "system_reserve_mib": reserve_mib,
                "projected_available_mib": projected_available,
            }
    elif mem_ctx.get("critical_pressure"):
        return {
            "kind": "memory",
            "memory_reason": "os_critical_pressure",
            "reason": "critical OS memory pressure",
            "required_memory_mib": cand_charge_mib,
            "memory_source": cand_source,
        }
    return None


def check_io_fit(candidate, running, io_state, *, warm_builds=None):
    """Under IO pressure allow at most one disk-heavy capture or cold build at a time."""
    if not (isinstance(io_state, dict) and io_state.get("io_pressured")):
        return None
    if not is_disk_heavy(candidate, warm_builds=warm_builds):
        return None
    heavy = [op for op in running if is_disk_heavy(op, warm_builds=warm_builds)]
    if not heavy:
        return None
    holder = heavy[0]
    return {
        "kind": "io_pressure",
        "reason": f"IO pressure ({holder.get('name') or holder.get('ticket')} already running disk-heavy work)",
        "blocking_ticket": holder.get("ticket"),
        "io_some_avg60": io_state.get("avg60"),
        "disk_heavy_running": len(heavy),
    }


def _lock_blocker(candidate, running):
    for entry in running:
        if resources.resource_conflict(candidate, entry):
            return {
                "kind": "lock",
                "reason": f"resource held by {entry['name']} ({entry['ticket']})",
                "blocking_ticket": entry["ticket"],
                "relevant_lock": resources._conflict_lock(candidate, entry),
                "lock_source": resources._entry_lock_source(entry),
            }
    return None


def _check_width_blocker(trial, records, running, limit, mem_ctx, memory_history, now,
                         *, live_charge_mib=None, measured_peak_mib=None, io_state=None,
                         warm_builds=None):
    used = sum(entry["workers"] for entry in running)
    free = max(0, limit - used)
    lock_blocker = _lock_blocker(trial, running)
    if lock_blocker is not None:
        return lock_blocker
    if used + trial["workers"] > limit:
        return {
            "kind": "capacity",
            "reason": "worker capacity",
            "required_workers": trial["workers"],
            "free_workers": free,
        }
    mem_blocker = check_memory_fit(
        trial["memory_mib"], trial["memory_source"], running, mem_ctx,
        memory_history=memory_history, live_charge_mib=live_charge_mib,
        measured_peak_mib=measured_peak_mib,
    )
    if mem_blocker is not None:
        return mem_blocker
    io_blocker = check_io_fit(trial, running, io_state, warm_builds=warm_builds)
    if io_blocker is not None:
        return io_blocker

    budget = mem_ctx["budget_mib"] if mem_ctx["enforced"] else None
    total_mib = mem_ctx.get("total_mib") if mem_ctx["enforced"] else None
    charge_fn = (
        (lambda op, w=None: _capped_memory_charge(op, w, budget, memory_history, total_mib=total_mib)[0])
        if budget is not None else None
    )
    estimate = trial.get("estimate")
    for entry in sorted(records, key=lambda item: (resources.order_of(item), item["ticket"])):
        if entry["state"] != "queued" or not resources.precedes(entry, trial):
            continue
        beside_cpu = sum(other["workers"] for other in running if not resources.resource_conflict(entry, other))
        cpu_conflict = beside_cpu + entry["workers"] + trial["workers"] > limit
        mem_conflict = False
        if budget is not None:
            beside_mem = sum(
                charge_fn(other, None) for other in running if not resources.resource_conflict(entry, other)
            )
            entry_mem = charge_fn(entry, minimum(entry))
            mem_conflict = beside_mem + entry_mem + trial["memory_mib"] > budget
        if not (resources.resource_conflict(trial, entry) or cpu_conflict or mem_conflict):
            continue
        start = resources.shadow_start(
            entry, running, now, capacity_limit=limit,
            memory_budget_mib=budget, memory_charge_fn=charge_fn,
        )
        if estimate is None or start is None or now + estimate > start:
            detail = {
                "kind": "earlier_operation",
                "reason": f"earlier operation: {entry['name']} ({entry['ticket']})",
                "blocking_ticket": entry["ticket"],
                "earlier_operation": {"ticket": entry["ticket"], "name": entry["name"]},
                "required_workers": trial["workers"],
                "free_workers": free,
            }
            lock = resources._conflict_lock(trial, entry)
            if lock is not None:
                detail["relevant_lock"] = lock
                source = resources._entry_lock_source(entry)
                if source is not None:
                    detail["lock_source"] = source
            return detail
    return None


def choose_grant(candidate, operations, *, capacity_limit=None, mem_ctx=None,
                 memory_history=None, io_state=None, warm_builds=None, now=None):
    """Choose the largest legal width satisfying CPU, memory, locks, and fairness."""
    now = time.time() if now is None else now
    limit = resources.capacity() if capacity_limit is None else capacity_limit
    ctx = mem_ctx if mem_ctx is not None else memory_context(operations=operations)
    permanent = check_schedulable(candidate, capacity_limit=limit, mem_ctx=ctx)
    if permanent is not None:
        return None, permanent

    running = [entry for entry in operations if entry.get("state") == "running"]
    lock_blocker = _lock_blocker(candidate, running)
    if lock_blocker is not None:
        return None, lock_blocker

    viable = schedulable_widths(candidate, capacity_limit=limit, mem_ctx=ctx)
    max_w = candidate["workers"]
    used = sum(entry["workers"] for entry in running)
    free = max(0, limit - used)
    fitting = [w for w in viable if w <= free]
    widths = fitting if fitting else [viable[0]]

    first_temp_blocker = None
    last_permanent_blocker = None
    budget = ctx["budget_mib"] if ctx["enforced"] else None
    total_mib = ctx.get("total_mib") if ctx["enforced"] else None
    for width in widths:
        trial = dict(candidate) if width == max_w else {**candidate, "workers": width, "estimate": None}
        charge_mib, charge_source, fixed_charge = _capped_memory_charge(
            trial, width, budget, memory_history, total_mib=total_mib,
        )
        solo_observed = (
            charge_source == "observed_peak" and not running
            and budget is not None and fixed_charge <= budget
        )
        live_charge_mib = fixed_charge if solo_observed else charge_mib
        measured_peak_mib = (
            operation_measured_peak_mib(trial, width, memory_history=memory_history, total_mib=total_mib)
            if solo_observed else None
        )
        trial["memory_mib"] = charge_mib
        trial["memory_source"] = charge_source
        blocker = _check_width_blocker(
            trial, operations, running, limit, ctx, memory_history, now,
            live_charge_mib=live_charge_mib, measured_peak_mib=measured_peak_mib,
            io_state=io_state, warm_builds=warm_builds,
        )
        if blocker is None:
            return trial, None
        if blocker.get("permanent"):
            last_permanent_blocker = blocker
        elif first_temp_blocker is None:
            first_temp_blocker = blocker
    return None, (first_temp_blocker if first_temp_blocker is not None else last_permanent_blocker)


def admission_block(entry, records, *, capacity_limit=None, mem_ctx=None, memory_history=None,
                    io_state=None, warm_builds=None, now=None):
    """A request can make progress once any of its stages could start; the detail explains its first wait."""
    waiting = request_waiting_admissions(entry)
    if not waiting:
        return None
    ctx = mem_ctx if mem_ctx is not None else memory_context(operations=records)
    details = []
    for spec in waiting:
        _, blocker = choose_grant({**spec, "ticket": "~"}, records, capacity_limit=capacity_limit,
                                  mem_ctx=ctx, memory_history=memory_history,
                                  io_state=io_state, warm_builds=warm_builds, now=now)
        details.append(blocker)
    return None if None in details else details[0]


def plan_batch_prefix(entries, operations, *, capacity_limit=None, batch_ceiling=None,
                      memory=None, pressure=None, memory_history=None, dedicated=None,
                      mem_ctx=None, io_state=None, warm_builds=None, platform_name=None,
                      now=None):
    """Batch membership is fixed before source capture. Invocations use their own reservations."""
    limit = resources.capacity() if capacity_limit is None else capacity_limit
    resolved_io = io_context(
        io_state=io_state, pressure=pressure, dedicated=dedicated,
        platform_name=platform_name, now=now,
    )
    max_batches = (
        batch_limit(capacity_limit=limit, io_state=resolved_io, dedicated=dedicated,
                    platform_name=platform_name, now=now)
        if batch_ceiling is None else batch_ceiling
    )
    ctx = mem_ctx if mem_ctx is not None else memory_context(
        memory=memory, pressure=pressure, dedicated=dedicated, operations=operations,
    )
    running = [e for e in entries if e.get("state") == "running" and e.get("kind") == "batch"]
    if len(running) >= max_batches:
        return []
    assigned = {member for entry in running for member in entry.get("members", [])}
    requests = [e for e in entries if e.get("kind") == "request" and e.get("state") != "running"
                and e["ticket"] not in assigned]
    older = []
    for start, candidate in enumerate(requests):
        if admission_block(candidate, [*older, *operations], capacity_limit=limit,
                           mem_ctx=ctx, memory_history=memory_history,
                           io_state=resolved_io, warm_builds=warm_builds, now=now) is None:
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
    return {"ticket": "~", "name": "Source capture", "locks": ["snapshot"], "workers": 1,
            "order": resources.order_of(entry)}


def can_start_capture(members, operations, *, capacity_limit=None, memory=None, pressure=None,
                      memory_history=None, dedicated=None, mem_ctx=None, io_state=None,
                      warm_builds=None, platform_name=None, now=None):
    """Return True when the batch leader's source capture can start immediately."""
    if not members:
        return False
    limit = resources.capacity() if capacity_limit is None else capacity_limit
    resolved_io = io_context(
        io_state=io_state, pressure=pressure, dedicated=dedicated,
        platform_name=platform_name, now=now,
    )
    ctx = mem_ctx if mem_ctx is not None else memory_context(
        memory=memory, pressure=pressure, dedicated=dedicated, operations=operations,
    )
    _, blocker = choose_grant(capture_request_spec(members[0]), operations, capacity_limit=limit,
                              mem_ctx=ctx, memory_history=memory_history,
                              io_state=resolved_io, warm_builds=warm_builds, now=now)
    return blocker is None


def host_snapshot(entries, operations, *, paused=False, capacity_limit=None, batch_ceiling=None,
                  memory=None, pressure=None, memory_history=None, dedicated=None,
                  mem_ctx=None, io_state=None, platform_name=None, now=None, monotonic=None,
                  revision=None):
    """Capture one consistent host-level resource and backlog snapshot for admission and status."""
    sampled_at = time.time() if now is None else now
    limit = resources.capacity() if capacity_limit is None else capacity_limit
    resolved_io = io_context(
        io_state=io_state, pressure=pressure, dedicated=dedicated,
        platform_name=platform_name, now=sampled_at,
    )
    max_batches = (
        batch_limit(capacity_limit=limit, io_state=resolved_io, dedicated=dedicated,
                    platform_name=platform_name, now=sampled_at)
        if batch_ceiling is None else batch_ceiling
    )
    running_ops = [op for op in operations if op.get("state") == "running"]
    reserved = sum(op["workers"] for op in running_ops)
    active = [e for e in entries if e.get("state") == "running" and e.get("kind") == "batch"]
    assigned = {member for entry in active for member in entry.get("members", [])}
    queued_requests = [e for e in entries if e.get("kind") == "request" and e.get("state") == "queued"
                       and e["ticket"] not in assigned]
    queued_stages = [op for op in operations if op.get("state") == "queued"]
    ctx = mem_ctx if mem_ctx is not None else memory_context(
        memory=memory, pressure=pressure, dedicated=dedicated, operations=operations,
    )
    charged_mib = sum(
        operation_memory_charge(op, memory_history=memory_history, total_mib=ctx.get("total_mib"))[0]
        for op in running_ops if not is_unclassifiable_legacy(op)
    )
    free_memory_mib = max(0, ctx["budget_mib"] - charged_mib) if ctx["budget_mib"] is not None else None
    return {
        "sampled_at": sampled_at,
        "sampled_monotonic": time.monotonic() if monotonic is None else monotonic,
        "scheduler_revision": scheduler_revision() if revision is None else revision,
        "paused": bool(paused),
        "workers": limit,
        "reserved_workers": reserved,
        "available_workers": max(0, limit - reserved),
        "memory_total_mib": ctx["total_mib"],
        "available_memory_mib": ctx["available_mib"],
        "system_reserve_mib": ctx["reserve_mib"],
        "memory_budget_mib": ctx["budget_mib"],
        "charged_memory_mib": charged_mib,
        "free_memory_mib": free_memory_mib,
        "memory_pressure_critical": ctx["critical_pressure"],
        "memory_attribution_available": ctx["operation_rss_mib"] is not None,
        "io_pressure": resolved_io,
        "active_batches": len(active),
        "batch_limit": max_batches,
        "queued_requests": len(queued_requests),
        "queued_stages": len(queued_stages),
    }


def _decision_base(snapshot, *, effective_min, requested_max, current_grant,
                   memory_mib=None, memory_source=None):
    return {
        "effective_min": effective_min,
        "requested_max": requested_max,
        "current_grant": current_grant,
        "memory_mib": memory_mib,
        "memory_source": memory_source,
        "available_workers": snapshot["available_workers"],
        "available_memory_mib": snapshot["available_memory_mib"],
        "memory_budget_mib": snapshot.get("memory_budget_mib"),
        "free_memory_mib": snapshot.get("free_memory_mib"),
        "active_batches": snapshot["active_batches"],
        "batch_limit": snapshot["batch_limit"],
        "sampled_at": snapshot["sampled_at"],
        "scheduler_revision": snapshot["scheduler_revision"],
    }


def decide_operation(candidate, operations, *, capacity_limit=None, paused=None, memory=None,
                     pressure=None, memory_history=None, dedicated=None, mem_ctx=None,
                     io_state=None, warm_builds=None, platform_name=None, snapshot=None,
                     now=None, entries=None):
    """Evaluate admission for one stage or invocation reservation at a frozen instant."""
    limit = ((snapshot["workers"] if snapshot is not None else resources.capacity())
             if capacity_limit is None else capacity_limit)
    raw_paused = (snapshot["paused"] if snapshot is not None else False) if paused is None else bool(paused)
    is_paused = operation_paused(candidate, raw_paused, entries)
    ctx = mem_ctx if mem_ctx is not None else memory_context(
        memory=memory, pressure=pressure, dedicated=dedicated, operations=operations,
    )
    snap = snapshot or host_snapshot([], operations, paused=is_paused, capacity_limit=limit,
                                     pressure=pressure, memory_history=memory_history,
                                     dedicated=dedicated, mem_ctx=ctx, io_state=io_state,
                                     platform_name=platform_name, now=now, monotonic=0.0)
    resolved_io = io_state if isinstance(io_state, dict) else snap.get("io_pressure")
    op_resources = effective_operation_resources(
        candidate, memory_history=memory_history, total_mib=ctx.get("total_mib"),
    )
    base = _decision_base(snap, **op_resources)
    if candidate.get("state") == "running":
        return {"admission_state": "running", "planned_grant": candidate.get("workers"),
                "planned_memory_mib": op_resources["memory_mib"], "first_blocker": None, **base}
    permanent = check_schedulable(candidate, capacity_limit=limit, mem_ctx=ctx)
    if permanent is not None:
        return {"admission_state": "unschedulable", "planned_grant": None,
                "planned_memory_mib": None, "first_blocker": permanent, **base}
    if is_paused:
        return {"admission_state": "paused", "planned_grant": None, "planned_memory_mib": None,
                "first_blocker": {"kind": "paused", "reason": "paused"}, **base}
    chosen, blocker = choose_grant(candidate, operations, capacity_limit=limit, mem_ctx=ctx,
                                   memory_history=memory_history, io_state=resolved_io,
                                   warm_builds=warm_builds, now=snap["sampled_at"])
    if blocker is not None:
        state = "unschedulable" if blocker.get("kind") == "unschedulable" else "blocked"
        return {"admission_state": state, "planned_grant": None, "planned_memory_mib": None,
                "first_blocker": blocker, **base}
    cold = is_cold_build(chosen, warm_builds=warm_builds)
    extra = {"cold_build": cold} if isinstance(cold, bool) else {}
    return {"admission_state": "admissible", "planned_grant": chosen["workers"],
            "planned_memory_mib": chosen["memory_mib"], "first_blocker": None, **extra,
            **{**base, "memory_mib": chosen["memory_mib"], "memory_source": chosen["memory_source"]}}


def _request_bounds(entry, *, memory_history=None, total_mib=None):
    normalized = [normalize_admission(spec, memory_history=memory_history, total_mib=total_mib)
                  for spec in request_admissions_list(entry)]
    if not normalized:
        workers = entry.get("workers")
        return workers, workers, normalized
    effective_min = min(spec["effective_min"] for spec in normalized)
    requested_max = max(spec["requested_max"] for spec in normalized)
    return effective_min, requested_max, normalized


def decide_request(entry, entries, operations, *, paused=False, capacity_limit=None, batch_ceiling=None,
                   memory=None, pressure=None, memory_history=None, dedicated=None, mem_ctx=None,
                   io_state=None, warm_builds=None, platform_name=None, snapshot=None, now=None,
                   assigned_batch=None):
    """Evaluate admission for one submitted request using the same path as execution and replay."""
    limit = ((snapshot["workers"] if snapshot is not None else resources.capacity())
             if capacity_limit is None else capacity_limit)
    ctx = mem_ctx if mem_ctx is not None else memory_context(
        memory=memory, pressure=pressure, dedicated=dedicated, operations=operations,
    )
    snap = snapshot or host_snapshot(entries, operations, paused=paused, capacity_limit=limit,
                                     batch_ceiling=batch_ceiling, pressure=pressure,
                                     memory_history=memory_history, dedicated=dedicated,
                                     mem_ctx=ctx, io_state=io_state, platform_name=platform_name,
                                     now=now, monotonic=0.0)
    resolved_io = io_state if isinstance(io_state, dict) else snap.get("io_pressure")
    effective_min, requested_max, normalized = _request_bounds(
        entry, memory_history=memory_history, total_mib=ctx.get("total_mib"),
    )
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
                _, first_blocker = choose_grant(op, operations, capacity_limit=limit, mem_ctx=ctx,
                                                memory_history=memory_history, io_state=resolved_io,
                                                warm_builds=warm_builds, now=snap["sampled_at"])
                if first_blocker is not None:
                    break
        return {"admission_state": "sharing", "admissions": normalized,
                "batch_ticket": batch_ticket, "first_blocker": first_blocker, **base}

    base = _decision_base(snap, effective_min=effective_min, requested_max=requested_max,
                          current_grant=entry.get("workers") if entry.get("state") == "running" else None)
    if entry.get("state") == "running":
        return {"admission_state": "running", "admissions": normalized, "first_blocker": None, **base}
    for spec in request_waiting_admissions(entry):
        permanent = check_schedulable(spec, capacity_limit=limit, mem_ctx=ctx)
        if permanent is not None:
            return {"admission_state": "unschedulable", "admissions": normalized,
                    "first_blocker": permanent, **base}
    if paused or snap["paused"]:
        return {"admission_state": "paused", "admissions": normalized,
                "first_blocker": {"kind": "paused", "reason": "paused"}, **base}
    if len(active) >= snap["batch_limit"]:
        blocker = {"kind": "batch_limit", "reason": "active batch limit",
                   "active_batches": len(active), "batch_limit": snap["batch_limit"]}
        return {"admission_state": "blocked", "admissions": normalized, "first_blocker": blocker, **base}

    eligible = plan_batch_prefix(entries, operations, capacity_limit=limit,
                                 batch_ceiling=snap["batch_limit"], pressure=pressure,
                                 memory_history=memory_history, mem_ctx=ctx,
                                 io_state=resolved_io, warm_builds=warm_builds,
                                 platform_name=platform_name, now=snap["sampled_at"])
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
        blocker = admission_block(entry, [*older, *operations], capacity_limit=limit,
                                  mem_ctx=ctx, memory_history=memory_history,
                                  io_state=resolved_io, warm_builds=warm_builds,
                                  now=snap["sampled_at"])
        if blocker is None and earlier:
            first_earlier = earlier[0]
            blocker = {
                "kind": "earlier_request",
                "reason": f"earlier request: {first_earlier['name']} ({first_earlier['ticket']})",
                "blocking_ticket": first_earlier["ticket"],
                "earlier_operation": {"ticket": first_earlier["ticket"], "name": first_earlier["name"]},
            }
        return {"admission_state": "blocked", "admissions": normalized, "first_blocker": blocker, **base}

    _, capture_blocker = choose_grant(capture_request_spec(eligible[0]), operations,
                                      capacity_limit=limit, mem_ctx=ctx,
                                      memory_history=memory_history, io_state=resolved_io,
                                      warm_builds=warm_builds, now=snap["sampled_at"])
    if capture_blocker is not None:
        if capture_blocker.get("relevant_lock") == "snapshot":
            capture_blocker = {**capture_blocker, "kind": "capture_lock"}
        return {"admission_state": "blocked", "admissions": normalized,
                "first_blocker": capture_blocker, **base}
    return {"admission_state": "admissible", "admissions": normalized, "first_blocker": None, **base}
