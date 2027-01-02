"""Bounded batches, independent subscribers, and retained verification receipts."""

import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import time
import uuid

import verification_advisories as advisories
from verification_lifecycle.digest import PreviewFilter, deliver, invocation_digest, request_digest
from verification_history import estimate, read_history, read_memory_peaks
from verification_plan import compatibility, outcome_exit
from verification_resources import dedicated_host, foreground_git_environment, order_of
from verification_lifecycle.admission import (
    DEFAULT_MAX_ACTIVE_BATCHES,
    MAX_REQUESTS,
    admission_block as _admission_block,
    can_start_capture,
    check_schedulable,
    decide_operation,
    decide_request,
    effective_operation_resources,
    host_snapshot,
    memory_context,
    memory_context_with_rss,
    plan_batch_prefix,
    request_admissions_list,
    request_waiting_admissions,
)
from verification_lifecycle.io_pressure import (
    read_io_state,
    read_warm_builds,
    record_io_sample,
)
from verification_lifecycle.memory import host_memory_mib, operation_floor_mib, operation_memory_charge
from verification_lifecycle.grants import minimum
from verification_health import annotate, identity, owner_identity, report
from artifact_paths import artifact_root, run_root
from verification_state import read_json, read_optional, write_json
from verification_lifecycle.terminal import Capability, TerminalSettlement
from verification_lifecycle.completion import Witness, recovered_outcome, sealed_receipt
from verification_lifecycle.provenance import (
    capture_submission_provenance,
    completion_notice,
    historical_evidence_record,
    request_selection,
)
KEEP_BATCHES = 20
MAX_RETAINED_BYTES = 512 * 1024 * 1024
LEASE_FD = 200


def write_lease(lease, entry):
    body = json.dumps(entry)
    body = body.ljust(max(len(body), os.fstat(lease.fileno()).st_size))
    lease.seek(0)
    lease.write(body)
    lease.flush()


def unfinished_receipt(directory, request, reason):
    source = read_optional(directory / "source.json") or {}
    resolved = read_optional(directory / "resolved-plan.json") or []
    request = next((member for member in resolved if member["ticket"] == request["ticket"]), request)
    progress = read_optional(directory / (request["ticket"] + ".progress.json")) or {}
    completed = set(progress.get("completed", []))
    return {"request": request["ticket"], "names": request["plan"]["names"], "batch_id": directory.name,
            "arguments": list(request.get("arguments") or []),
            "selection": request_selection(request.get("arguments") or []),
            "source_root": request["source"], **source, "status": "unverified", "exit_code": 2,
            "reason": reason, "finished_at": time.time(), "evidence": progress.get("evidence", []),
            "unverified_stages": [stage["name"] for index, stage in enumerate(request["plan"]["stages"])
                                  if index not in completed]}


def recover_abandoned(entry):
    if entry.get("kind") != "batch":
        return
    directory = Path(entry["directory"])
    plan = read_optional(directory / "plan.json")
    if plan is None or (directory / "finished.json").exists():
        return
    unverify_cleanup(directory, plan["requests"])
    for request in plan["requests"]:
        receipt = directory / (request["ticket"] + ".json")
        if not receipt.exists():
            write_json(receipt, unfinished_receipt(directory, request, "All batch execution processes exited"))
    outcome = ({"status": "unverified", "exit_code": 2} if
               entry.get("terminal_settlement", {}).get("unverified") is True else
               recovered_outcome(directory, plan["requests"]))
    write_json(directory / "finished.json", {"finished_at": time.time(), **outcome,
               "supervised": False, "cleanup_verified": False, "witness_completed": False})


def active_members(queue, members):
    with queue.locked():
        live = {entry["ticket"] for entry in queue.entries()}
    return live.intersection(members)


def admissions(entry):
    return request_admissions_list(entry)


def waiting_admissions(entry):
    return request_waiting_admissions(entry)


def admission_block(entry, records):
    """A request can make progress once any of its stages could start; the detail explains its first wait."""
    return _admission_block(entry, records)


def admission_blocked(entry, records):
    detail = admission_block(entry, records)
    return detail["reason"] if detail is not None else None


def batch_prefix(entries, operations, *, memory_history=None, mem_ctx=None,
                 io_state=None, warm_builds=None, batch_ceiling=None):
    """Batch membership is fixed before source capture. Invocations are admitted through their own
    reservations, which `operations` already carries."""
    return plan_batch_prefix(entries, operations, batch_ceiling=batch_ceiling,
                             memory_history=memory_history, mem_ctx=mem_ctx,
                             io_state=io_state, warm_builds=warm_builds)


def can_start_batch(entries, operations, ticket, *, paused=False, memory_history=None,
                    mem_ctx=None, io_state=None, warm_builds=None):
    """Return the batch prefix to launch when `ticket` is the eligible leader and capture is unblocked."""
    if paused:
        return []
    members = batch_prefix(entries, operations, memory_history=memory_history, mem_ctx=mem_ctx,
                           io_state=io_state, warm_builds=warm_builds)
    if not members or members[0]["ticket"] != ticket:
        return []
    if not can_start_capture(members, operations, memory_history=memory_history, mem_ctx=mem_ctx,
                             io_state=io_state, warm_builds=warm_builds):
        return []
    return members


def _apply_blocker_fields(target, blocker):
    if blocker is None:
        return
    for key in ("blocking_ticket", "relevant_lock", "lock_source",
                "required_workers", "free_workers", "earlier_operation",
                "memory_reason", "required_memory_mib", "memory_source",
                "charged_memory_mib", "memory_budget_mib", "free_memory_mib",
                "available_memory_mib", "system_reserve_mib", "permanent",
                "io_some_avg60", "disk_heavy_running"):
        if blocker.get(key) is not None:
            target[key] = blocker[key]


def _operation_scope(op, run_kinds):
    if op.get("locks") == ["snapshot"] and op.get("name") == "Source capture":
        return "capture"
    kind = run_kinds.get(op.get("batch"))
    if kind == "batch":
        return "stage"
    return "invocation"


def status_details(queue):
    status = queue.status()
    paused = bool(status["paused"])
    cap_workers = (status.get("capacity") or {}).get("workers")
    memory_history = read_memory_peaks(queue)
    io_state = read_io_state(queue, dedicated=dedicated_host())
    warm_builds = read_warm_builds(queue)
    mem_ctx = memory_context(operations=status["operations"])
    snapshot = host_snapshot(status["runs"], status["operations"], paused=paused,
                             capacity_limit=cap_workers,
                             memory_history=memory_history,
                             mem_ctx=mem_ctx,
                             io_state=io_state)
    status["sampled_at"] = snapshot["sampled_at"]
    status["sampled_monotonic"] = snapshot["sampled_monotonic"]
    status["scheduler_revision"] = snapshot["scheduler_revision"]
    status["io_pressure"] = snapshot["io_pressure"]
    status.setdefault("capacity", {}).update(
        workers=snapshot["workers"],
        reserved=snapshot["reserved_workers"],
        available=snapshot["available_workers"],
        memory_total_mib=snapshot["memory_total_mib"],
        available_memory_mib=snapshot["available_memory_mib"],
        system_reserve_mib=snapshot["system_reserve_mib"],
        memory_budget_mib=snapshot["memory_budget_mib"],
        charged_memory_mib=snapshot["charged_memory_mib"],
        free_memory_mib=snapshot["free_memory_mib"],
        active_batches=snapshot["active_batches"],
        batch_limit=snapshot["batch_limit"],
    )
    status["backlog"] = {
        "queued_requests": snapshot["queued_requests"],
        "queued_stages": snapshot["queued_stages"],
        "active_batches": snapshot["active_batches"],
        "batch_limit": snapshot["batch_limit"],
    }
    run_kinds = {entry["ticket"]: entry.get("kind") for entry in status["runs"]}
    reservations_by_batch = {}
    for operation in status["operations"]:
        op_decision = decide_operation(operation, status["operations"], paused=paused,
                                       entries=status["runs"], memory_history=memory_history,
                                       mem_ctx=mem_ctx, io_state=io_state, warm_builds=warm_builds,
                                       snapshot=snapshot)
        operation.update(effective_operation_resources(
            operation, memory_history=memory_history, total_mib=mem_ctx.get("total_mib"),
        ))
        operation["scope"] = _operation_scope(operation, run_kinds)
        operation["admission_state"] = op_decision["admission_state"]
        operation["first_blocker"] = op_decision["first_blocker"]
        if operation.get("state") == "queued" and op_decision["first_blocker"] is not None:
            operation["blocked_on"] = op_decision["first_blocker"]["reason"]
            _apply_blocker_fields(operation, op_decision["first_blocker"])
        batch_ticket = operation.get("batch")
        if batch_ticket is not None:
            reservations_by_batch.setdefault(batch_ticket, []).append(operation)
    for entry in status["runs"]:
        entry["scheduler_revision"] = entry.get("scheduler_revision") or "unknown"
        entry_reservations = reservations_by_batch.get(entry["ticket"], [])
        reservation = entry_reservations[0] if entry_reservations else None
        if entry_reservations:
            res_details = []
            for op in entry_reservations:
                op_detail = {
                    "ticket": op["ticket"],
                    "name": op.get("name"),
                    "state": op.get("state"),
                    "scope": op.get("scope"),
                    "locks": op.get("locks", []),
                    "requested_max": op["requested_max"],
                    "effective_min": op["effective_min"],
                    "current_grant": op["current_grant"],
                    "memory_mib": op.get("memory_mib"),
                    "memory_source": op.get("memory_source"),
                    "admission_state": op["admission_state"],
                    "blocked_on": op.get("blocked_on"),
                    "first_blocker": op.get("first_blocker"),
                    **({"lock_source": op["lock_source"]} if op.get("lock_source") is not None else {}),
                }
                if op.get("state") == "queued" and op.get("admission_state") != "paused":
                    _apply_blocker_fields(op_detail, op.get("first_blocker"))
                res_details.append(op_detail)
            entry["reservations"] = res_details
            running_ops = [op for op in entry_reservations if op.get("state") == "running"]
            if entry.get("kind") == "batch":
                entry["requested_max"] = sum(op.get("requested_max", op.get("workers", 0)) for op in entry_reservations)
                entry["effective_min"] = sum(minimum(op) for op in entry_reservations)
                entry["current_grant"] = (sum(op.get("workers", 0) for op in running_ops)
                                          if running_ops else None)
                entry["admission_state"] = "capturing" if entry.get("phase") == "capture" else "running"
                entry["first_blocker"] = next(
                    (op.get("first_blocker") for op in entry_reservations
                     if op.get("state") == "queued" and op.get("first_blocker") is not None),
                    None,
                )
        if reservation is not None and entry.get("kind") != "batch":
            if "label" in reservation and "label" not in entry:
                entry["label"] = reservation["label"]
            entry["requested_max"] = reservation["requested_max"]
            entry["effective_min"] = reservation["effective_min"]
            entry["current_grant"] = reservation["current_grant"]
            if reservation.get("lock_source") is not None:
                entry["lock_source"] = reservation["lock_source"]
        elif reservation is None and entry.get("admission"):
            admission = entry["admission"]
            entry["requested_max"] = admission.get("workers", entry.get("workers"))
            entry["effective_min"] = minimum(admission)
            entry["current_grant"] = admission.get("workers") if entry["state"] == "running" else None
        if entry.get("kind") == "batch":
            entry.setdefault("admission_state", "capturing" if entry.get("phase") == "capture" else "running")
            entry["progress"] = read_optional(Path(entry["directory"]) / "progress.json")
            continue
        assigned = read_optional(queue.root / (entry["ticket"] + ".batch.json"))
        if entry.get("kind") == "request":
            decision = decide_request(entry, status["runs"], status["operations"], paused=paused,
                                      memory_history=memory_history, mem_ctx=mem_ctx,
                                      io_state=io_state, warm_builds=warm_builds,
                                      snapshot=snapshot, assigned_batch=assigned)
            entry["admission_state"] = decision["admission_state"]
            entry["first_blocker"] = decision["first_blocker"]
            entry["admission_decision"] = decision
            if assigned:
                entry.update(state="sharing", batch=assigned)
                entry["current_grant"] = decision["current_grant"]
                continue
            if entry["state"] != "queued":
                if reservation is not None and reservation.get("locks"):
                    entry.setdefault("relevant_lock", reservation["locks"][0])
                continue
            blocker = decision["first_blocker"]
            entry["blocked_on"] = blocker["reason"] if blocker is not None else None
            _apply_blocker_fields(entry, blocker)
            continue
        if assigned:
            entry.update(state="sharing", batch=assigned)
            continue
        if entry["state"] != "queued":
            entry["admission_state"] = "running"
            entry["first_blocker"] = None
            if reservation is not None and reservation.get("locks"):
                entry.setdefault("relevant_lock", reservation["locks"][0])
            continue
        if paused:
            entry["admission_state"] = "paused"
            entry["first_blocker"] = {"kind": "paused", "reason": "paused"}
            entry["blocked_on"] = "paused"
        elif reservation is not None:
            decision = decide_operation(reservation, status["operations"], paused=False,
                                        memory_history=memory_history, mem_ctx=mem_ctx, snapshot=snapshot)
            entry["admission_state"] = decision["admission_state"]
            entry["first_blocker"] = decision["first_blocker"]
            entry["admission_decision"] = decision
            blocker = decision["first_blocker"]
            entry["blocked_on"] = blocker["reason"] if blocker is not None else reservation.get("blocked_on")
            _apply_blocker_fields(entry, blocker)
        else:
            entry["admission_state"] = "admissible"
            entry["first_blocker"] = None
            entry["blocked_on"] = None
    return advisories.observe(queue, annotate(queue, status))


def launch(queue, members, environment, lock_file):
    """Transfer the active lease to a supervisor independent of every subscriber."""
    first = members[0]
    batch_id = uuid.uuid4().hex
    directory = artifact_root(first["source"]) / "verification" / batch_id
    directory.mkdir(parents=True, mode=0o700)
    directory.chmod(0o700)
    ticket = first["ticket"] + "-batch"
    entry = {"kind": "batch", "ticket": ticket, "pid": os.getpid(), "name": "verification batch",
             "phase": "capture", "run_root": str(run_root(environment)),
             "lease_fd": LEASE_FD,
             "source": first["source"], "workers": first["workers"], "state": "running",
             "queued_at": first["queued_at"], "started_at": time.time(), "batch_id": batch_id,
             "members": [member["ticket"] for member in members], "directory": str(directory)}
    lease_path = queue.root / (ticket + ".lease")
    with lease_path.open("x+") as lease:
        lock_file(lease)
        write_lease(lease, entry)
        write_json(directory / "plan.json", {"batch": entry, "requests": members})
        for member in members:
            write_json(queue.root / (member["ticket"] + ".batch.json"), {"directory": str(directory), "ticket": ticket})
        env = foreground_git_environment(
            {**environment, "PW_TEST_EXECUTION_ROOT": str(queue.root), "PW_TEST_EXECUTION_TICKET": ticket})
        options = {"start_new_session": True, "pass_fds": (lease.fileno(),)}
        with (directory / "batch.log").open("ab", buffering=0) as log:
            try:
                child = subprocess.Popen([sys.executable, str(Path(__file__).with_name("test-execution.py")),
                                          "batch-supervise", "--", str(directory), str(lease.fileno())],
                                         cwd=first["source"], env=env, stdin=subprocess.DEVNULL,
                                         stdout=log, stderr=log, **options)
                entry["pid"] = child.pid
                entry["owner_identity"] = identity(child.pid)
                write_lease(lease, entry)
            except BaseException:
                lease_path.unlink(missing_ok=True)
                raise
    return child


def request_admissions(queue, plan, requested, environment=None, *, repo_root=None):
    """One admission per distinct stage declaration, with the shortest estimate among the stages sharing it."""
    from verification_plan import catalog
    from verification_resources import admission_identity, allocated_resources, demand, stage_profile
    data = catalog()
    history = read_history(queue)
    memory_history = read_memory_peaks(queue)
    total_mib = host_memory_mib().get("total_mib")
    env = environment or {}
    found = {}
    for stage in plan["stages"]:
        spec = stage_profile(queue, stage, data, requested, env)
        workers = demand(spec, requested)
        admission = allocated_resources(spec, workers=workers, repo_root=repo_root, environment=env)
        admission["name"] = stage["name"]
        admission["estimate"] = estimate(history, stage["name"])
        if "floor" in spec:
            admission["floor"] = spec["floor"]
        floor_mib, _ = operation_floor_mib(admission)
        if floor_mib:
            admission["memory_floor_mib"] = floor_mib
        charge_mib, charge_source = operation_memory_charge(
            admission, workers, memory_history=memory_history, total_mib=total_mib,
        )
        admission["memory_mib"] = charge_mib
        admission["memory_source"] = charge_source
        key = json.dumps(admission_identity(admission), sort_keys=True)
        known = found.get(key)
        if known is None or (admission["estimate"] is not None
                             and (known["estimate"] is None or admission["estimate"] < known["estimate"])):
            found[key] = admission
    return list(found.values())


def subscribe(queue, lease_class, lock_file, root, binary, arguments, plan, environment):
    requested = int(environment["PW_TEST_WORKERS"])
    admissions = request_admissions(queue, plan, requested, environment, repo_root=root)
    name = ", ".join(plan["names"])
    for spec in admissions:
        permanent = check_schedulable(spec)
        if permanent is not None:
            reason = f"Unschedulable on this host: {permanent['reason']}"
            print(f"test execution: {name}: {reason}", file=sys.stderr, flush=True)
            deliver(invocation_digest(name, 2, status="unverified", reason=reason))
            return 2
    descriptor = {"kind": "request", "source": str(Path(root).resolve()), "binary": str(Path(binary).resolve()),
                  "arguments": arguments, "plan": plan, "admissions": admissions, "admission": admissions[0],
                  "compatibility": compatibility(root, binary, environment),
                  "provenance": capture_submission_provenance(root, binary, arguments, plan, environment)}
    supervisor = None
    assignment = None
    log = None
    preview = PreviewFilter()
    last_notice = 0.0
    last_state = None
    with lease_class(queue, name, int(environment["PW_TEST_WORKERS"]), descriptor) as lease:
        print("test execution: wait on this command session for the result; no status polling is needed",
              file=sys.stderr, flush=True)
        assignment_path = queue.root / (lease.entry["ticket"] + ".batch.json")
        try:
            while True:
                unschedulable_reason = None
                base_ctx = memory_context()
                with queue.locked():
                    entries = queue.entries()
                    paused = (queue.root / "paused.json").exists()
                    if assignment_path.exists():
                        assignment = read_json(assignment_path)
                    else:
                        for spec in request_waiting_admissions(lease.entry):
                            permanent = check_schedulable(spec, mem_ctx=base_ctx)
                            if permanent is not None:
                                unschedulable_reason = f"Unschedulable on this host: {permanent['reason']}"
                                break
                        if unschedulable_reason is None and not paused:
                            from verification_resources import entries as reservations
                            operations = reservations(queue, lock_file)
                            io_state = record_io_sample(queue, dedicated=dedicated_host())
                            ctx = memory_context_with_rss(base_ctx, operations)
                            members = can_start_batch(entries, operations, lease.entry["ticket"],
                                                      paused=paused, memory_history=read_memory_peaks(queue),
                                                      mem_ctx=ctx, io_state=io_state,
                                                      warm_builds=read_warm_builds(queue))
                            if members:
                                supervisor = launch(queue, members, environment, lock_file)
                                assignment = read_json(assignment_path)
                                entries = queue.entries()
                if unschedulable_reason is not None:
                    print(f"test execution: {name}: {unschedulable_reason}", file=sys.stderr, flush=True)
                    deliver(invocation_digest(name, 2, status="unverified", reason=unschedulable_reason))
                    return 2
                if assignment:
                    directory = Path(assignment["directory"])
                    if log is None:
                        print(f"test execution: {name} joined batch {directory.name} (receipt {directory / (lease.entry['ticket'] + '.json')})",
                              file=sys.stderr, flush=True)
                        log = (directory / "batch.log").open("rb")
                    output = log.read()
                    if output:
                        sys.stdout.buffer.write(preview.feed(output))
                        sys.stdout.buffer.flush()
                    receipt = directory / (lease.entry["ticket"] + ".json")
                    if receipt.exists():
                        value = read_json(receipt)
                        if value["status"] == "passed" and not sealed_receipt(directory, value):
                            if not (directory / "finished.json").exists() and any(
                                    e["ticket"] == assignment["ticket"] for e in entries):
                                time.sleep(0.05)
                                continue
                            value.update(status="unverified", exit_code=2, reason="Request ownership was not sealed")
                            write_json(receipt, value)
                        batch_plan = read_optional(directory / "plan.json") or {}
                        members = batch_plan.get("batch", {}).get("members", [])
                        live = {e["ticket"] for e in entries}.intersection(members) - {lease.entry["ticket"]}
                        # Wait for snapshot cleanup when no other active member remains.
                        if all((directory / (member + ".json")).exists() for member in live) and not (directory / "finished.json").exists():
                            time.sleep(0.05)
                            continue
                        sys.stdout.buffer.write(preview.feed(log.read()) + preview.finish())
                        sys.stdout.buffer.flush()
                        result = value
                        evidence_path = os.environ.get("PW_TEST_JOB_EVIDENCE_PATH")
                        if evidence_path:
                            write_json(evidence_path, historical_evidence_record(
                                result.get("names") or list(plan["names"]),
                                result.get("selection") or request_selection(arguments),
                                source_commit=result.get("source_commit"),
                                source_tree=result.get("source_tree"),
                                receipt=f"{result['batch_id']}/{result['request']}",
                            ))
                        notice = completion_notice(result, receipt)
                        print(notice, file=sys.stderr, flush=True)
                        final = read_optional(directory / "finished.json") or {}
                        # The receipt keeps the tool's own code; the caller gets
                        # the runner's verdict.
                        verdict = 2 if final.get("status") == "unverified" else outcome_exit(
                            result["exit_code"], result["status"] != "unverified")
                        if verdict:
                            overridden = final.get("status") == "unverified" and result["status"] != "unverified"
                            deliver(request_digest(result, receipt, directory, verdict, late=notice,
                                                   status="unverified" if overridden else None,
                                                   reason=final.get("reason") if overridden else None))
                        return verdict
                    if not any(e["ticket"] == assignment["ticket"] for e in entries):
                        result = unfinished_receipt(directory, lease.entry, "Batch exited without completing this request")
                        write_json(receipt, result)
                        notice = f"test execution: {result['reason']}; receipt {receipt}"
                        print(notice, file=sys.stderr, flush=True)
                        sys.stdout.buffer.write(preview.finish())
                        sys.stdout.buffer.flush()
                        deliver(request_digest(result, receipt, directory, 2, late=notice))
                        return 2
                state = "sharing active verification" if assignment else ("paused" if paused else "waiting for admission")
                if state != last_state:
                    print(f"test execution: {name}: {state}", file=sys.stderr, flush=True)
                    last_state = state
                if time.monotonic() - last_notice >= 30:
                    report(queue, lease.entry["ticket"])
                    last_notice = time.monotonic()
                time.sleep(0.25)
        except KeyboardInterrupt:
            reason = "Interrupted before this request had a result; shared work may continue"
            if assignment:
                directory = Path(assignment["directory"])
                cancelled = read_optional(directory / (lease.entry["ticket"] + ".cancelled.json"))
                partial = unfinished_receipt(directory, lease.entry, (cancelled or {}).get("reason") or reason)
                partial.update(status="cancelled" if cancelled else "unverified", exit_code=130)
                deliver(request_digest(partial, directory / (lease.entry["ticket"] + ".json"), directory, 130))
            else:
                deliver(invocation_digest(name, 130, status="unverified", reason=reason))
            raise
        finally:
            if log:
                log.close()
            assignment_path.unlink(missing_ok=True)
            if supervisor is not None:
                # Polling reaps completed supervisors without stopping active batches.
                supervisor.poll()


def stop_child(child):
    if child.poll() is not None:
        return
    if os.name == "nt":
        subprocess.run(["taskkill", "/PID", str(child.pid), "/T", "/F"], capture_output=True, check=False)
    else:
        try:
            os.killpg(child.pid, signal.SIGTERM)
        except ProcessLookupError:
            child.wait()
            return
    try:
        child.wait(timeout=10)
    except subprocess.TimeoutExpired:
        if os.name == "nt":
            child.kill()
        else:
            try:
                os.killpg(child.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
        child.wait()


def inherited_custody(environment):
    """Descriptors this process received at exec that its children must hold too: the batch lease, the
    admitting reservation and the source snapshot's leases. An open number proves inheritance only before
    the process opens files of its own, so each entry point reads this once at start and hands it to its
    spawners. Probed later, the number can name another thread's file that closes before the child starts."""
    if os.name == "nt":
        return ()
    candidates = [int(environment.get("PW_TEST_EXECUTION_FD", LEASE_FD))]
    if environment.get("PW_TEST_RESOURCE_FD"):
        candidates.append(int(environment["PW_TEST_RESOURCE_FD"]))
    if environment.get("PW_SOURCE_SNAPSHOT_COMMIT"):
        candidates.extend([7, 8])
    held = []
    for fd in dict.fromkeys(candidates):
        try:
            os.fstat(fd)
        except OSError:
            continue
        held.append(fd)
    return tuple(held)


def child_options(custody):
    """Spawn options handing the child exactly the custody descriptors its caller holds."""
    if os.name == "nt":
        return {}
    return {"start_new_session": True, "pass_fds": tuple(custody)}


def inherited_lease(queue, entry, lock_file):
    """A held open-file description survives reparenting after a supervisor crash."""
    if os.name == "nt":
        return False
    try:
        descriptor = entry.get("lease_fd", LEASE_FD)
        held = os.fstat(descriptor)
        expected = (queue.root / (entry["ticket"] + ".lease")).stat()
        if (held.st_dev, held.st_ino) != (expected.st_dev, expected.st_ino):
            return False
        with os.fdopen(os.dup(descriptor), "r+") as lease:
            lock_file(lease, blocking=False)
        return True
    except OSError:
        return False


def wait_members(queue, entry, child, witness=None):
    while child.poll() is None:
        if witness is not None:
            witness.drain()
        if not active_members(queue, entry["members"]):
            stop_child(child)
            break
        time.sleep(0.1)
    code = child.wait()
    if witness is not None:
        witness.drain()
    return code


def restore_batch_descriptor(capability):
    # This single-threaded supervisor owns reserved descriptor 200. Stage threads
    # use their reservation's current descriptor and never restore FD numbers.
    if capability.file.fileno() != LEASE_FD:
        os.dup2(capability.file.fileno(), LEASE_FD, inheritable=True)
        capability.file.close()
        capability.file = os.fdopen(LEASE_FD, "r+")
    os.environ["PW_TEST_EXECUTION_FD"] = str(LEASE_FD)


def capture_source(queue, directory, capability):
    command = ["bash", "scripts/repo-snapshot-lock.sh", "read", "--", "bash",
               "scripts/test-source-snapshot.sh", "capture"]
    captured = directory / "capture.commit"
    with captured.open("wb") as output:
        child = subprocess.Popen(command, cwd=capability.entry["source"], stdout=output,
                                 **child_options((capability.file.fileno(),)))
        with queue.locked():
            capability.entry.update(child_pid=child.pid, child_identity=identity(child.pid))
            write_lease(capability.file, capability.entry)
        terminal = False
        blocked = False
        try:
            code = wait_members(queue, capability.entry, child)
            terminal = True
        finally:
            stop_child(child)
            if terminal:
                blocked = TerminalSettlement(queue, capability, child).finish()
            restore_batch_descriptor(capability)
    return (2 if blocked else code), captured.read_text().strip()


def unverify_cleanup(directory, requests, witness=None):
    for request in requests:
        path = directory / (request["ticket"] + ".json")
        receipt = read_optional(path)
        sealed = receipt is not None and (witness.sealed(receipt) if witness else sealed_receipt(directory, receipt))
        if receipt and receipt["status"] == "passed" and not sealed:
            receipt.update(status="unverified", exit_code=2, reason="Terminal producer cleanup was unverified")
            write_json(path, receipt)


def supervise(queue, directory, inherited_fd):
    directory = Path(directory)
    plan = read_json(directory / "plan.json")
    entry = plan["batch"]
    os.dup2(inherited_fd, LEASE_FD, inheritable=True)
    if inherited_fd != LEASE_FD:
        os.close(inherited_fd)
    capability = Capability(queue.root / (entry["ticket"] + ".lease"), os.fdopen(LEASE_FD, "r+"), entry)
    os.environ["PW_TEST_EXECUTION_FD"] = str(LEASE_FD)
    child = None
    witness = Witness(directory)
    cleanup_blocked = False
    normal = False
    commit = None
    code = 2
    try:
        with queue.locked():
            entry["pid"] = os.getpid()
            entry["owner_identity"] = owner_identity(os.getpid())
            entry["phase"] = "capture"
            write_lease(capability.file, entry)
        print(f"test execution: admitted batch {entry['batch_id']} ({len(plan['requests'])} requests, worker budget {entry['workers']})", flush=True)
        code, commit = capture_source(queue, directory, capability)
        if code == 0 and active_members(queue, entry["members"]):
            if len(commit) not in {40, 64} or any(c not in "0123456789abcdef" for c in commit):
                raise ValueError("Source capture did not produce a commit identity")
            command = ["bash", "scripts/test-source-snapshot.sh", "run-commit", commit, "--", sys.executable,
                       "scripts/test-execution.py", "batch-execute", "--", str(directory)]
            with queue.locked():
                entry.pop("terminal_settlement", None)
                options = child_options((capability.file.fileno(), witness.writer))
                environment = dict(os.environ, PW_TEST_COMPLETION_FD=str(witness.writer))
                child = subprocess.Popen(command, cwd=entry["source"], env=environment, **options)
                witness.launched(commit)
                entry.update(child_pid=child.pid, child_identity=identity(child.pid))
                write_lease(capability.file, entry)
            code = wait_members(queue, entry, child, witness)
    finally:
        if child is not None:
            stop_child(child)
            # The executor may have updated phase/operation facts during execution.
            capability.file.seek(0)
            capability.entry = json.load(capability.file)
            witness.drain()
            unverify_cleanup(directory, plan["requests"], witness)
            summary = read_optional(directory / "summary.json") or {}
            normal = (witness.completed(child.returncode) and type(summary.get("requests")) is int
                      and summary["requests"] == len(plan["requests"])
                      and summary.get("source_commit") == commit
                      and all((directory / (r["ticket"] + ".json")).exists() for r in plan["requests"]))
            if normal:
                cleanup_blocked = TerminalSettlement(queue, capability, child).finish(
                    lambda: unverify_cleanup(directory, plan["requests"], witness))
            else:
                # A dead executor cannot declare its still-running stages terminal.
                # Preserve inherited kernel/source custody and the existing orphan recovery.
                cleanup_blocked = True
                unverify_cleanup(directory, plan["requests"], witness)
        for member in plan["requests"]:
            receipt = directory / (member["ticket"] + ".json")
            if not receipt.exists():
                write_json(receipt, unfinished_receipt(directory, member,
                                                       "Verification interrupted or source capture failed"))
        witness.close()
        with queue.locked():
            # Publish the live owner's verdict before empty-custody recovery can run.
            finished = {"finished_at": time.time(),
                        "status": "unverified" if cleanup_blocked or code in {2, 130, 143} else "completed",
                        "exit_code": 2 if cleanup_blocked else code,
                        "supervised": True, "cleanup_verified": not cleanup_blocked,
                        "witness_completed": bool(normal), "source_commit": commit,
                        "batch_directory": str(directory.resolve()),
                        "witness_seals": dict(witness.requests)}
            if os.name != "nt":
                finished["uid"] = os.getuid()
            write_json(directory / "finished.json", finished)
            capability.file.close()
            queue.entries()
        prune(queue, Path(entry["source"]))
    return 2 if cleanup_blocked else code


def prune(queue, root):
    root = root.resolve()
    directory = artifact_root(root) / "verification"
    if not directory.is_dir():
        return
    with queue.locked():
        live = queue.entries()
        protected = {e.get("directory") for e in live}
        live_requests = {e["ticket"] for e in live}
        batches = sorted((p for p in directory.iterdir() if (p / "finished.json").is_file()),
                         key=lambda p: (p / "finished.json").stat().st_mtime, reverse=True)
        retained_bytes = 0
        for index, old in enumerate(batches):
            plan = read_json(old / "plan.json")
            size = sum(p.stat().st_size for p in old.rglob("*") if p.is_file())
            in_use = str(old) in protected or live_requests.intersection(plan["batch"]["members"])
            if in_use or index == 0 or (index < KEEP_BATCHES and retained_bytes + size <= MAX_RETAINED_BYTES):
                retained_bytes += size
                continue
            subprocess.run(["git", "-C", str(root), "update-ref", "-d", "refs/verification/batches/" + old.name],
                           check=False, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            shutil.rmtree(old)
