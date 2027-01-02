"""Compare admission waits on one trace using two trusted verification checkouts."""

import argparse
import inspect
import json
import math
from pathlib import Path
import subprocess
import sys


def prepare(events, *, operations_fn=None):
    """Hold recorded batch membership fixed. Follow-up operations move with their triggering transition."""
    if operations_fn is None:
        from verification_lifecycle.queue_trace import operations as operations_fn
    leases = {rows[0][1]["ticket"]: rows[0][1] for key, rows in events.items() if key.endswith(".lease")}
    jobs = list(operations_fn(events))
    for job in jobs:
        parent = leases.get(job["batch"], {})
        job["members"] = parent.get("members", [job["batch"]])
        job["capture"] = job.get("kind") == "batch"
        job["state"] = "queued"
        if job["capture"]:
            job["order"] = int(job["queued_at"] * 1e9)
            arrivals = [leases[t]["queued_at"] for t in job["members"] if t in leases]
            job["arrival"] = max([job["arrival"], *arrivals])
        else:
            prior = [(p[key], p["ticket"], key) for p in jobs if p != job and p["batch"] == job["batch"]
                     for key in ("actual", "end") if p[key] is not None and p[key] <= job["arrival"]]
            if prior:
                at, ticket, key = max(prior)
                job["anchor"] = (ticket, key, job["arrival"] - at)
    return leases, jobs


def outstanding(leases, events, grouped, transitions, now, future):
    """Preserve the active batch limit and earlier subscribers still awaiting capture."""
    active = []
    waiting = []
    assigned = {member for entry in leases.values() for member in entry.get("members", [])}
    for ticket, lease in leases.items():
        changes = events[ticket + ".lease"]
        released = changes[-1][0] if changes[-1][1] is None else None
        if lease.get("kind") == "batch":
            stages = grouped.get(ticket, [])
            if any(job["capture"] for job in stages) and (ticket, "actual") not in transitions:
                continue
            if released is not None and stages and all((j["ticket"], "end") in transitions for j in stages):
                released += max(transitions[j["ticket"], "end"] for j in stages) - max(j["end"] for j in stages)
            elif stages:
                released = None
            destination, value = active, lease
        elif lease.get("kind") == "request" and ticket not in assigned and lease["queued_at"] <= now:
            destination, value = waiting, dict(lease, compatibility=ticket)
        else:
            continue
        if released is not None:
            if released <= now:
                continue
            future.append(released)
        destination.append(value)
    return active, waiting


def _active_pressure(pressure_samples, now):
    sample = None
    for at, value in pressure_samples:
        if at <= now:
            sample = value
        else:
            break
    return sample


def _blocker_bucket(blocker):
    if blocker is None:
        return None
    kind = blocker.get("kind")
    if kind in {"lock", "capture_lock"}:
        return "lock_wait"
    if kind in {"capacity", "memory", "io_pressure"}:
        return "resource_wait"
    if kind == "batch_limit":
        return "batch_limit_wait"
    if kind == "paused":
        return "pause_wait"
    if kind == "earlier_operation":
        return "lock_wait" if blocker.get("relevant_lock") is not None else "resource_wait"
    return "other_wait"


def _target_admission_module(batch_module):
    """Load admission.py only when the target checkout itself defines it."""
    target_scripts = Path(batch_module.__file__).resolve().parent
    candidate = target_scripts / "verification_lifecycle" / "admission.py"
    if not candidate.is_file():
        return None
    import verification_lifecycle.admission as admission
    if Path(admission.__file__).resolve().parent.parent != target_scripts:
        return None
    return admission


def _legacy_bind_blocked_reason(batch_module, resources_module, now_fn):
    """Bind virtual-clock blocked_reason only when replaying an older checkout without admission.py."""
    batch_module.blocked_reason = lambda candidate, records: resources_module.blocked_reason(
        candidate, records, now_fn())


def _legacy_replay_admit(job, records, limit, now, resources_module):
    """Legacy admission check used only when replaying an older checkout without admission.py."""
    candidate = resources_module.allocated(job, records, limit)
    if resources_module.blocked_reason(candidate, records, now) is not None:
        return None
    return candidate


def replay(trace, *, parsed_trace=None, operations_fn=None):
    """Run the checkout's real admission functions with a virtual clock and the recorded worker limit."""
    import verification_resources as resources
    previous_capacity = resources.capacity
    try:
        return _replay_with_capacity(trace, parsed_trace=parsed_trace, operations_fn=operations_fn)
    finally:
        resources.capacity = previous_capacity


def _replay_with_capacity(trace, *, parsed_trace=None, operations_fn=None):
    import verification_batch as batch
    import verification_resources as resources
    if parsed_trace is None:
        from verification_lifecycle.queue_trace import read_trace_full
        parsed_trace = read_trace_full(trace)
    admission = _target_admission_module(batch)
    header, begin, end, events, pressure_samples = parsed_trace
    limit = header["capacity"]
    batch_ceiling = header.get("batch_limit")
    replay_memory = (
        {"total_mib": header["memory_total_mib"], "available_mib": None, "operation_rss_mib": None}
        if header.get("memory_total_mib") is not None
        else {"total_mib": None, "available_mib": None, "operation_rss_mib": None}
    )
    adm_params = (
        inspect.signature(admission.decide_operation).parameters
        if admission is not None else ()
    )
    replay_dedicated = bool(header.get("dedicated", False))
    mem_kw = {}
    if "memory" in adm_params:
        mem_kw["memory"] = replay_memory
    if "dedicated" in adm_params:
        if "dedicated" in header:
            mem_kw["dedicated"] = replay_dedicated
        elif header.get("memory_total_mib") is not None:
            mem_kw["dedicated"] = False
    supports_pressure = "pressure" in adm_params
    supports_io = "io_state" in adm_params
    supports_entries = "entries" in adm_params
    has_io_pressure = (
        isinstance(header.get("io_pressure_state"), dict)
        or any(isinstance(val, dict) and "io_pressure_state" in val for _, val in pressure_samples)
    )
    replay_platform = header.get("platform") or ("linux" if has_io_pressure else sys.platform)
    leases, jobs = prepare(events, operations_fn=operations_fn)
    grouped = {}
    for job in jobs:
        grouped.setdefault(job["batch"], []).append(job)
    resources.capacity = lambda: limit
    now = begin
    if admission is None:
        _legacy_bind_blocked_reason(batch, resources, lambda: now)
    transitions = {}
    pauses = events.get("paused", [])
    pending = list(jobs)
    running = []
    wait_breakdown = {}
    first_blockers = {}

    def launch(job, at):
        ticket = job["ticket"]
        transitions[ticket, "actual"] = at
        if job["end"] is not None:
            transitions[ticket, "end"] = at + job["end"] - job["actual"]
        job.update(state="running", started_at=at)
        running.append(job)
        pending.remove(job)

    for job in jobs:
        if job["actual"] is not None and job["actual"] < begin:
            launch(job, job["actual"])

    while pending and now < end:
        future = [at for at, _ in pauses if at > now]
        future.extend(at for at, _ in pressure_samples if at > now)
        paused = next((state for at, state in reversed(pauses) if at <= now), False)
        pressure = _active_pressure(pressure_samples, now) if supports_pressure else None
        extra_kw = {**mem_kw, **({"pressure": pressure} if supports_pressure else {})}
        effective_ceiling = batch_ceiling
        if admission is not None and supports_io and has_io_pressure:
            stored_io = None
            if isinstance(pressure, dict) and isinstance(pressure.get("io_pressure_state"), dict):
                stored_io = pressure["io_pressure_state"]
            elif isinstance(header.get("io_pressure_state"), dict):
                stored_io = header["io_pressure_state"]
            io_state = admission.io_context(
                pressure={"io_pressure_state": stored_io} if stored_io is not None else None,
                dedicated=replay_dedicated,
                platform_name=replay_platform,
                now=now,
            )
            effective_ceiling = admission.batch_limit(
                capacity_limit=limit, io_state=io_state,
                dedicated=replay_dedicated, platform_name=replay_platform, now=now,
            )
            extra_kw["io_state"] = io_state
            extra_kw["platform_name"] = replay_platform
        for job in running.copy():
            finish = transitions.get((job["ticket"], "end"), end)
            if finish <= now:
                running.remove(job)
                continue
            future.append(finish)
            for offset, remaining in job["releases"]:
                if job["started_at"] + offset <= now:
                    job["workers"] = min(job["workers"], remaining)
                else:
                    future.append(job["started_at"] + offset)
        ready = []
        for job in pending.copy():
            arrival = job["arrival"]
            if "anchor" in job:
                ticket, key, offset = job["anchor"]
                if (ticket, key) not in transitions:
                    continue
                arrival = transitions[ticket, key] + offset
            if arrival > now:
                future.append(arrival)
                continue
            if job["actual"] is None:
                # A withdrawal is a blocker only while it was waiting. Never invent its runtime.
                if job["end"] is not None and job["end"] <= now:
                    pending.remove(job)
                    continue
                future.append(job["end"] or end)
            ready.append(job)
        ready.sort(key=lambda row: (resources.order_of(row), row["ticket"]))
        reservations = [row for row in ready if not row["capture"]]
        requests = [dict(leases[m], compatibility=row["ticket"]) for row in ready if row["capture"]
                    for m in row["members"] if m in leases]
        active, waiting = outstanding(leases, events, grouped, transitions, now, future)
        requests = sorted(requests + waiting, key=resources.order_of)
        all_entries = active + requests
        records = running + reservations
        if paused:
            eligible = []
        elif admission is not None:
            eligible = admission.plan_batch_prefix(all_entries, records, capacity_limit=limit,
                                                   batch_ceiling=effective_ceiling, now=now, **extra_kw)
        else:
            eligible = batch.batch_prefix(all_entries, records)
        for job in ready:
            if job["actual"] is None or paused and leases.get(job["batch"], {}).get("kind") == "invocation":
                continue
            if job["capture"] and (not eligible or job["ticket"] != eligible[0]["compatibility"]):
                continue
            if admission is not None:
                decision = admission.decide_operation(
                    job, records, paused=False, capacity_limit=limit, now=now, **extra_kw,
                )
                if decision["admission_state"] != "admissible":
                    continue
                granted = decision["planned_grant"]
                if granted != job["workers"]:
                    job.update(workers=granted, estimate=None)
                if decision.get("planned_memory_mib") is not None:
                    job["memory_mib"] = decision["planned_memory_mib"]
                if decision.get("memory_source") is not None:
                    job["memory_source"] = decision["memory_source"]
                if isinstance(decision.get("cold_build"), bool):
                    job["cold_build"] = decision["cold_build"]
            else:
                candidate = _legacy_replay_admit(job, records, limit, now, resources)
                if candidate is None:
                    continue
                job.update(candidate)
            launch(job, now)
            break
        else:
            if not future:
                break
            next_now = min(future)
            dt = max(0.0, min(next_now, end) - now)
            if dt > 0 and admission is not None:
                counted_requests = set()
                for req in requests:
                    ticket = req["ticket"]
                    decision = admission.decide_request(req, all_entries, records, paused=paused,
                                                        capacity_limit=limit, batch_ceiling=effective_ceiling,
                                                        now=now, **extra_kw)
                    blocker = decision["first_blocker"]
                    if blocker is not None:
                        counted_requests.add(ticket)
                        first_blockers.setdefault(ticket, blocker)
                        bucket = _blocker_bucket(blocker)
                        if bucket:
                            counts = wait_breakdown.setdefault(ticket, {})
                            counts[bucket] = round(counts.get(bucket, 0.0) + dt, 6)
                op_entries_kw = {"entries": all_entries} if supports_entries else {}
                for res in reservations:
                    parent = leases.get(res["batch"], {})
                    parent_kind = parent.get("kind")
                    if parent_kind == "invocation":
                        ticket = res["batch"]
                        decision = admission.decide_operation(res, records, paused=paused,
                                                              capacity_limit=limit,
                                                              now=now, **op_entries_kw, **extra_kw)
                        blocker = decision["first_blocker"]
                        if blocker is not None:
                            first_blockers.setdefault(ticket, blocker)
                            bucket = _blocker_bucket(blocker)
                            if bucket:
                                counts = wait_breakdown.setdefault(ticket, {})
                                counts[bucket] = round(counts.get(bucket, 0.0) + dt, 6)
                    elif parent_kind == "batch":
                        members = [m for m in parent.get("members", []) if m not in counted_requests]
                        if not members:
                            continue
                        decision = admission.decide_operation(res, records, paused=paused,
                                                              capacity_limit=limit,
                                                              now=now, **op_entries_kw, **extra_kw)
                        blocker = decision["first_blocker"]
                        if blocker is not None:
                            bucket = _blocker_bucket(blocker)
                            for member_ticket in members:
                                counted_requests.add(member_ticket)
                                first_blockers.setdefault(member_ticket, blocker)
                                if bucket:
                                    counts = wait_breakdown.setdefault(member_ticket, {})
                                    counts[bucket] = round(counts.get(bucket, 0.0) + dt, 6)
            now = next_now
    return waits(leases, jobs, transitions, begin, events=events,
                 wait_breakdown=wait_breakdown, first_blockers=first_blockers)


def waits(leases, jobs, transitions, begin, *, events=None, wait_breakdown=None, first_blockers=None):
    """One line per request, including requests without a start before recording stopped."""
    rows = {}
    wait_breakdown = wait_breakdown or {}
    first_blockers = first_blockers or {}
    for ticket, lease in leases.items():
        if lease.get("kind") not in {"request", "invocation"}:
            continue
        names = set(lease.get("stages", lease["name"].split(", ")))
        work = [job for job in jobs if ticket in job["members"] and not job["capture"]
                and names.intersection(job["name"].split(", "))]
        captures = [job for job in jobs if ticket in job["members"] and job["capture"]]
        observed = min((job["actual"] for job in work if job["actual"] is not None), default=None)
        projected = min((transitions[job["ticket"], "actual"] for job in work
                         if (job["ticket"], "actual") in transitions), default=None)
        arrival = lease["queued_at"]
        prep_seconds = None
        if captures:
            cap_job = captures[0]
            cap_start = transitions.get((cap_job["ticket"], "actual"))
            cap_end = transitions.get((cap_job["ticket"], "end"))
            if cap_start is not None and cap_end is not None:
                prep_seconds = round(max(0.0, cap_end - cap_start), 6)
        stage_ends = [transitions[job["ticket"], "end"] for job in work
                      if (job["ticket"], "end") in transitions]
        execution_seconds = None
        if projected is not None and len(stage_ends) == len(work) and stage_ends:
            execution_seconds = round(max(0.0, max(stage_ends) - projected), 6)
        observed_ends = [job["end"] for job in work if job.get("end") is not None]
        collection_seconds = None
        if events and observed_ends:
            lease_rows = events.get(ticket + ".lease", [])
            if lease_rows and lease_rows[-1][1] is None:
                released_at = lease_rows[-1][0]
                last_stage_end = max(observed_ends)
                if released_at >= last_stage_end:
                    collection_seconds = round(released_at - last_stage_end, 6)
        breakdown = wait_breakdown.get(ticket, {})
        queue_wait = round(projected - arrival, 6) if projected is not None else None
        rows[ticket] = {
            "name": lease["name"],
            "queued_at": arrival,
            "already_queued": arrival < begin,
            "observed": observed - arrival if observed is not None else None,
            "wait": projected - arrival if projected is not None else None,
            "first_blocker": first_blockers.get(ticket),
            "phases": {
                "source_preparation": prep_seconds,
                "queue_wait": queue_wait,
                "lock_wait": breakdown.get("lock_wait", 0.0),
                "resource_wait": breakdown.get("resource_wait", 0.0),
                "batch_limit_wait": breakdown.get("batch_limit_wait", 0.0),
                "pause_wait": breakdown.get("pause_wait", 0.0),
                "execution": execution_seconds,
                "collection": collection_seconds,
            },
        }
    return rows


def replay_snapshot(entries, operations, *, capacity_limit, paused=False, batch_ceiling=None,
                    now=None):
    """Evaluate one frozen queue snapshot through the unified admission decision path."""
    from verification_lifecycle.admission import decide_operation, decide_request, host_snapshot
    snap = host_snapshot(entries, operations, paused=paused, capacity_limit=capacity_limit,
                         batch_ceiling=batch_ceiling, now=now)
    request_decisions = {}
    for entry in entries:
        if entry.get("kind") == "request":
            request_decisions[entry["ticket"]] = decide_request(
                entry, entries, operations, paused=paused, capacity_limit=capacity_limit,
                batch_ceiling=batch_ceiling, snapshot=snap, now=snap["sampled_at"])
    operation_decisions = {
        op["ticket"]: decide_operation(op, operations, paused=paused, capacity_limit=capacity_limit,
                                       snapshot=snap, now=snap["sampled_at"])
        for op in operations if op.get("ticket")
    }
    return {"host": snap, "requests": request_decisions, "operations": operation_decisions}


def replay_admissions_snapshot(host_record, *, now=None):
    """Replay a stored host admissions record (such as admissions.json) through the unified decision path."""
    capacity_limit = host_record["capacity"]["workers"]
    entries = []
    operations = []
    running_batches = 0
    for index, row in enumerate(host_record.get("operations", [])):
        op_ticket = f"op-{index}"
        op = {
            "ticket": op_ticket,
            "name": row["name"],
            "state": row["state"],
            "workers": row["workers"],
            "requested_max": row.get("requested_max") or row["workers"],
            "locks": list(row.get("locks") or []),
            "shared_locks": list(row.get("shared_locks") or []),
            "order": index,
        }
        if row["state"] == "running":
            batch_ticket = f"batch-{running_batches}"
            running_batches += 1
            op["batch"] = batch_ticket
            entries.append({
                "kind": "batch",
                "ticket": batch_ticket,
                "name": "verification batch",
                "state": "running",
                "phase": "capture" if row["name"] == "Source capture" else "execution",
                "workers": row["workers"],
                "members": [],
                "queued_at": float(index),
                "started_at": float(index),
            })
        else:
            op["batch"] = f"batch-queued-{index}"
        operations.append(op)
    base_order = len(operations) + 1
    for index, req in enumerate(host_record.get("requests", [])):
        ticket = f"req-{index}"
        admission = dict(req["admission"])
        entries.append({
            "kind": "request",
            "ticket": ticket,
            "name": f"request-{index}",
            "state": "queued",
            "workers": admission["workers"],
            "queued_at": float(base_order + index),
            "order": base_order + index,
            "compatibility": f"compat-{index}",
            "admissions": [admission],
            "admission": admission,
        })
    return replay_snapshot(
        entries, operations, capacity_limit=capacity_limit,
        paused=bool(host_record.get("paused")),
        batch_ceiling=host_record["capacity"].get("batches"),
        now=now,
    )


def compare(path, checkouts):
    trace = path.read_bytes()
    results = []
    for checkout in checkouts:
        scripts = checkout.resolve() / "scripts"
        if not (scripts / "verification_resources.py").is_file():
            raise ValueError(f"No verification scheduler in {checkout}")
        # Isolate the checkout's imports and capacity binding. Never write bytecode into it.
        child = subprocess.run([sys.executable, "-I", "-B", __file__, "--project", str(scripts)],
                               input=trace, capture_output=True)
        if child.returncode:
            raise ValueError(child.stderr.decode().strip())
        results.append(json.loads(child.stdout))
    before, after = results
    for ticket in sorted(before, key=lambda t: (before[t]["queued_at"], t)):
        row = before[ticket]
        row["before"] = row.pop("wait")
        yield {"ticket": ticket, **row, "after": after[ticket]["wait"]}


def _module_inside(module, root):
    paths = []
    mod_file = getattr(module, "__file__", None)
    if mod_file:
        paths.append(mod_file)
    mod_path = getattr(module, "__path__", None)
    if mod_path:
        paths.extend(mod_path)
    for raw in paths:
        try:
            Path(raw).resolve().relative_to(root)
            return True
        except (OSError, ValueError, TypeError):
            continue
    return False


def main():
    if len(sys.argv) == 3 and sys.argv[1] == "--project":
        replaying_scripts = Path(__file__).resolve().parents[1]
        sys.path.insert(0, str(replaying_scripts))
        from verification_lifecycle.queue_trace import operations as replaying_operations, read_trace_full
        parsed_trace = read_trace_full(sys.stdin)
        for mod_name, module in list(sys.modules.items()):
            if mod_name != __name__ and _module_inside(module, replaying_scripts):
                sys.modules.pop(mod_name, None)
        sys.path[0] = sys.argv[2]
        print(json.dumps(replay(None, parsed_trace=parsed_trace, operations_fn=replaying_operations)))
        return
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--record", type=float, metavar="SECONDS", help="write a read-only queue trace to stdout")
    parser.add_argument("paths", nargs="*", type=Path, metavar="PATH", help="trace, before checkout, after checkout")
    args = parser.parse_args()
    if args.record is not None:
        if args.paths or not math.isfinite(args.record) or args.record <= 0:
            parser.error("recording requires a positive duration and no paths")
        from verification_lifecycle.queue_trace import record
        record(args.record)
    elif len(args.paths) == 3:
        for result in compare(args.paths[0], args.paths[1:]):
            print(json.dumps(result))
    else:
        parser.error("provide a trace and two checkout paths")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OSError, TypeError, KeyError) as error:
        sys.exit(f"queue replay: {error}")
