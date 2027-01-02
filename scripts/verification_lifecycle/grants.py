"""Choose the width of a bounded stage before launching any of its children."""


def allocation(locks, workers, shared_locks=()):
    return {"locks": locks, "shared_locks": list(shared_locks), "workers": workers}


def minimum(candidate):
    """A caller may have explicitly requested fewer workers than the profile floor."""
    return min(candidate.get("floor", candidate["workers"]), candidate["workers"])


def grant(candidate, records, capacity):
    """Return the demand to check. Below the floor, full demand keeps the stage waiting."""
    free = capacity - sum(entry["workers"] for entry in records if entry["state"] == "running")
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
    if not packages:
        return 1
    slots = min(len(packages), int(bounds["GO_TEST_P"]))
    width = int(bounds["GOMAXPROCS"])
    assigned = slots * width
    if assigned >= workers:
        return workers
    measured = [durations[name] for name in packages if name in durations]
    if len(measured) >= 2 and max(measured) * len(measured) > sum(measured):
        return workers
    return max(1, assigned)


def phase_spec(spec, requested_workers=None, *, serial=False, fixed=False,
               packages=None, bounds=None, durations=None):
    """Compute the effective resource spec for one stage phase before launching children."""
    if serial:
        return allocation(list(spec.get("locks", ())), 1, spec.get("shared_locks", ()))
    if fixed and "floor" in spec:
        return {k: v for k, v in spec.items() if k != "floor"}
    if "floor" not in spec or requested_workers is None or not packages or bounds is None:
        return dict(spec)
    width = useful_width(requested_workers, packages, bounds, durations or {})
    return {**spec, "workers": min(requested_workers, max(spec["floor"], width))}
