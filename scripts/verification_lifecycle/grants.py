"""Choose the width of a bounded stage before launching any of its children."""


def minimum(candidate):
    """A caller may have explicitly requested fewer workers than the profile floor."""
    return min(candidate.get("floor", candidate["workers"]), candidate["workers"])


def grant(candidate, records, capacity):
    """Return the demand to check. Below the floor, full demand keeps the stage waiting."""
    present = {entry.get("ticket") for entry in records if entry.get("ticket")}
    used = sum(entry["workers"] for entry in records
               if entry["state"] == "running"
               and (not entry.get("parent_ticket") or entry["parent_ticket"] not in present))
    free = capacity - used
    return min(free, candidate["workers"]) if free >= minimum(candidate) else candidate["workers"]


def limited_git(environment):
    """A Git child may be one of several build or test children in the same grant."""
    env = dict(environment)
    index = int(env.get("GIT_CONFIG_COUNT", 0))
    for key in ("checkout.workers", "pack.threads", "index.threads", "grep.threads"):
        env[f"GIT_CONFIG_KEY_{index}"] = key
        env[f"GIT_CONFIG_VALUE_{index}"] = "1"
        index += 1
    env["GIT_CONFIG_COUNT"] = str(index)
    return env


def allocated(candidate, records, capacity):
    """A forecast for a higher parallelism cannot justify backfill at a smaller grant."""
    workers = grant(candidate, records, capacity)
    if workers == candidate["workers"]:
        return candidate
    return {**candidate, "workers": workers, "estimate": None}


def useful_width(workers, packages, bounds, durations):
    """Release rounding slack only when no measured package could use a wider share."""
    slots = min(len(packages), int(bounds["GO_TEST_P"]))
    width = int(bounds["GOMAXPROCS"])
    assigned = slots * width
    if assigned >= workers:
        return workers
    measured = [durations[name] for name in packages if name in durations]
    if len(measured) >= 2 and max(measured) * len(measured) > sum(measured):
        return workers
    return assigned
