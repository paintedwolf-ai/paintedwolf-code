"""Compare admission waits on one trace using two trusted verification checkouts."""

import argparse
import json
import math
from pathlib import Path
import subprocess
import sys


def prepare(events):
    """Hold recorded batch membership fixed. Follow-up operations move with their triggering transition."""
    from verification_lifecycle.queue_trace import operations
    leases = {rows[0][1]["ticket"]: rows[0][1] for key, rows in events.items() if key.endswith(".lease")}
    jobs = list(operations(events))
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


def replay(trace):
    """Run the checkout's real admission functions with a virtual clock and the recorded worker limit."""
    import verification_batch as batch
    import verification_resources as resources
    from verification_lifecycle.queue_trace import read_trace
    limit, begin, end, events = read_trace(trace)
    leases, jobs = prepare(events)
    grouped = {}
    for job in jobs:
        grouped.setdefault(job["batch"], []).append(job)
    resources.capacity = lambda: limit
    batch.blocked_reason = lambda candidate, records: resources.blocked_reason(candidate, records, now)
    transitions = {}
    pauses = events.get("paused", [])
    pending = list(jobs)
    running = []
    now = begin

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
        paused = next((state for at, state in reversed(pauses) if at <= now), False)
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
        eligible = batch.batch_prefix(active + requests, running + reservations) if not paused else []
        for job in ready:
            if job["actual"] is None or paused and leases.get(job["batch"], {}).get("kind") == "invocation":
                continue
            if job["capture"] and (not eligible or job["ticket"] != eligible[0]["compatibility"]):
                continue
            records = running + reservations
            candidate = resources.allocated(job, records, limit, now)
            if resources.blocked_reason(candidate, records, now) is not None:
                continue
            job.update(candidate)
            launch(job, now)
            break
        else:
            if not future:
                break
            now = min(future)
    return waits(leases, jobs, transitions, begin)


def waits(leases, jobs, transitions, begin):
    """One line per request, including requests without a start before recording stopped."""
    rows = {}
    for ticket, lease in leases.items():
        if lease.get("kind") not in {"request", "invocation"}:
            continue
        names = set(lease.get("stages", lease["name"].split(", ")))
        work = [job for job in jobs if ticket in job["members"] and not job["capture"]
                and names.intersection(job["name"].split(", "))]
        observed = min((job["actual"] for job in work if job["actual"] is not None), default=None)
        projected = min((transitions[job["ticket"], "actual"] for job in work
                         if (job["ticket"], "actual") in transitions), default=None)
        arrival = lease["queued_at"]
        rows[ticket] = {"name": lease["name"], "queued_at": arrival, "already_queued": arrival < begin,
                        "observed": observed - arrival if observed is not None else None,
                        "wait": projected - arrival if projected is not None else None}
    return rows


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


def main():
    if len(sys.argv) == 3 and sys.argv[1] == "--project":
        sys.path[:0] = [sys.argv[2], str(Path(__file__).resolve().parents[1])]
        print(json.dumps(replay(sys.stdin)))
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
