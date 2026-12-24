"""Withdraw one queued or running verification request, with a recorded reason."""

import json
import os
from pathlib import Path
import signal
import subprocess
import time

from verification_batch import status_details
from verification_health import ADVERSE_STATES, ownership, process_snapshot
import verification_lifecycle.custody as custody
from verification_state import read_state, write_json

if os.name != "nt":
    from verification_lifecycle import run_lease

USAGE = 'usage: ./task test:cancel -- <ticket> --reason "<why>" [--force]'
MAX_RECORDS = 64
RELEASE_SECONDS = 15
RECLAIM_SECONDS = 5


def parse(arguments):
    ticket, reason, force = None, None, False
    index = 0
    while index < len(arguments):
        name, separator, value = arguments[index].partition("=")
        if name == "--force":
            force = True
        elif name == "--reason":
            if not separator:
                index += 1
                value = arguments[index] if index < len(arguments) else ""
            if not value or value.startswith("-"):
                raise ValueError(f"--reason requires text. {USAGE}")
            reason = value
        elif name.startswith("-"):
            raise ValueError(f"unsupported option {arguments[index]!r}. {USAGE}")
        elif ticket is not None:
            raise ValueError(f"cancel one request at a time. {USAGE}")
        else:
            ticket = arguments[index]
        index += 1
    if not ticket or not reason:
        raise ValueError(f"a ticket and a reason are required. {USAGE}")
    return ticket, reason, force


def select(entries, prefix):
    """Tickets are long; a prefix addresses one request as long as it stays unambiguous."""
    matches = [entry for entry in entries if entry["ticket"].startswith(prefix)]
    exact = [entry for entry in matches if entry["ticket"] == prefix]
    requests = [entry for entry in matches if entry.get("kind") == "request"]
    for candidates in (exact, requests, matches):
        if len(candidates) == 1:
            return candidates[0]
    if not matches:
        raise ValueError(f"no queued or running request matches ticket {prefix!r}; inspect ./task test:status")
    raise ValueError(f"ticket {prefix!r} matches {len(matches)} entries: "
                     + ", ".join(f"{entry['name']} ({entry['ticket']})" for entry in matches))


def batch_of(status, entry):
    assignment = entry.get("batch")
    if not assignment:
        return None
    return next((run for run in status["runs"] if run["ticket"] == assignment["ticket"]), None)


def shared_with_others(status, entry):
    batch = batch_of(status, entry)
    if batch is None:
        return False
    live = {run["ticket"] for run in status["runs"]}
    return bool(set(batch.get("members", [])).intersection(live) - {entry["ticket"]})


def refusal(status, entry, force):
    if entry.get("kind") == "batch":
        live = {run["ticket"] for run in status["runs"]}
        members = [member for member in entry.get("members", []) if member in live]
        if not members:
            # Every subscriber is gone, so only leftover holders keep this lease.
            return None
        return (f"{entry['ticket']} is the shared batch supervisor, not a request. Cancel the request that no "
                f"longer needs its result: {', '.join(members)}")
    if force or entry["state"] == "queued":
        return None
    if shared_with_others(status, entry):
        return None
    health = (entry.get("health") or {}).get("state")
    if health in ADVERSE_STATES:
        return None
    observed = f"health is {health}" if health else "it has no adverse health observation"
    return (f"{entry['name']} ({entry['ticket']}) is verifying work no other request shares and {observed}. "
            f"Cancelling discards that work; pass --force with a reason if that is what you intend")


def record(queue, status, entry, reason, force):
    value = {"ticket": entry["ticket"], "name": entry["name"], "state": entry["state"],
             "source": entry.get("source"), "reason": reason, "forced": force,
             "cancelled_at": time.time(), "cancelled_by": os.getpid()}
    if entry.get("job"):
        from verification_jobs import record_cancellation
        record_cancellation(entry["job"], value)
    batch = batch_of(status, entry)
    if batch is not None and batch.get("directory"):
        # The executor attaches this reason to the member's cancelled receipt.
        write_json(Path(batch["directory"]) / (entry["ticket"] + ".cancelled.json"), value)
    with queue.locked():
        path = queue.root / "cancellations.json"
        log = read_state(path).get("cancellations", [])
        log = [item for item in log if isinstance(item, dict)][-(MAX_RECORDS - 1):]
        write_json(path, {"cancellations": [*log, value]})
    return value


def released(queue, ticket):
    with queue.locked():
        return all(entry["ticket"] != ticket for entry in queue.entries())


def await_release(queue, ticket, seconds):
    deadline = time.monotonic() + seconds
    while not released(queue, ticket) and time.monotonic() < deadline:
        time.sleep(0.1)
    return released(queue, ticket)


def reclaim(queue, entry):
    """Stop every process holding the request's lease so a withdrawal always releases admission.

    Only the run's own descendants inherit its lease descriptor, and status readers open leases
    only under the queue lock, so every holder listed under that lock belongs to the run, including
    processes that left its process group and survived its supervisor.
    """
    ticket = entry["ticket"]
    path = queue.root / (ticket + ".lease")
    stopped = {}
    killed = set()
    for signum in (signal.SIGTERM, signal.SIGKILL):
        with queue.locked():
            try:
                holders = custody.lease_holders(path) - {os.getpid()}
            except FileNotFoundError:
                break
            names = custody.commands(holders)
            for pid in sorted(holders):
                try:
                    os.kill(pid, signum)
                except ProcessLookupError:
                    continue
                stopped[pid] = {"pid": pid, "command": names.get(pid, stopped.get(pid, {}).get("command")),
                                "signal": signal.Signals(signum).name}
                if signum == signal.SIGKILL:
                    killed.add((pid, custody.birth(pid)))
        if await_release(queue, ticket, RECLAIM_SECONDS):
            break
    else:
        # A killed holder may still wait on a mount of its own run.
        # Leases written before the temp volume was recorded lived under /tmp.
        root = Path(entry["run_root"]) if entry.get("run_root") else Path(f"/tmp/paintedwolf-test-runs-{os.getuid()}")
        run_lease.collect_runs(frozenset(killed), root)
        await_release(queue, ticket, RECLAIM_SECONDS)
    return [stopped[pid] for pid in sorted(stopped)]


def cancel(queue, arguments):
    prefix, reason, force = parse(arguments)
    status = status_details(queue)
    entry = select(status["runs"], prefix)
    refused = refusal(status, entry, force)
    if refused:
        raise ValueError(refused)
    if os.name == "nt":
        raise ValueError("cancellation needs the POSIX process sampler to prove the owner before signalling it; "
                         "interrupt the command that holds the request instead")
    value = record(queue, status, entry, reason, force)
    # Creation identity keeps a recycled pid from being signalled in the owner's place.
    owner = ownership(entry.get("pid"), entry.get("owner_identity"), process_snapshot())
    if owner == "present":
        try:
            os.kill(entry["pid"], signal.SIGTERM)
        except (OSError, TypeError):
            owner = "exited"
    value["owner"] = owner
    # A present owner gets the ordinary path first so it can write its own cancelled receipt.
    value["released"] = await_release(queue, entry["ticket"], RELEASE_SECONDS if owner == "present" else 0)
    if not value["released"]:
        value["reclaimed"] = reclaim(queue, entry)
        value["released"] = released(queue, entry["ticket"])
    print(json.dumps(value, indent=2, sort_keys=True))
    return 0 if value["released"] else 2
