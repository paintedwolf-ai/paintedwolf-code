"""CPU reservations and exclusive resource leases for verification operations."""

import json
import os
import shlex
import time
import uuid

from ci_policy.resources import race_worker_cap
from verification_health import owner_identity
from verification_lifecycle.go_flags import go_flags
from verification_lifecycle.grants import allocated, minimum, phase_spec
from verification_lifecycle.io_pressure import (
    cache_present_for,
    entry_build_caches,
    is_build_operation,
    is_cold_build,
    read_warm_builds,
    record_io_sample,
)
from verification_lifecycle.terminal import UNSETTLED, retained
from verification_history import estimate, package_durations, read_history, read_memory_peaks
from verification_plan import stage_key

if os.name != "nt":
    import fcntl


class UnschedulableError(RuntimeError):
    """Raised when no eligible width for an operation can fit on this host even alone."""

    def __init__(self, blocker):
        super().__init__(blocker.get("reason") or "operation cannot fit on this host")
        self.blocker = dict(blocker)


def dedicated_host():
    """A dedicated host, such as a hosted CI runner, has no neighboring work to leave room for."""
    return os.environ.get("PW_TEST_HOST", "shared") == "dedicated"


def capacity():
    return worker_budget({})


def memory_workers():
    # Two GiB per worker keeps parallel race and integration builds out of swap.
    try:
        total = os.sysconf("SC_PAGE_SIZE") * os.sysconf("SC_PHYS_PAGES")
    except (AttributeError, ValueError, OSError):
        return os.cpu_count() or 1
    return max(1, total // (2 << 30))


def host_capacity():
    configured = os.environ.get("PW_TEST_CAPACITY")
    if configured is not None:
        if not configured.isdigit() or int(configured) < 1:
            raise ValueError("PW_TEST_CAPACITY must be a positive integer")
        return int(configured)
    cpus = os.cpu_count() or 1
    return max(1, min(cpus if dedicated_host() else cpus * 3 // 4, memory_workers()))


def worker_budget(environment):
    limit = host_capacity()
    requested = int(environment.get("PW_TEST_WORKERS", limit))
    if not 1 <= requested <= limit:
        raise ValueError(f"PW_TEST_WORKERS must be between 1 and {limit} (the shared worker capacity)")
    return requested


# A detached git daemon inherits the lease and reservation descriptors and outlives the run that
# started it, which keeps the run admitted after it finishes.
GIT_FOREGROUND_CONFIG = (("core.fsmonitor", "false"), ("gc.autoDetach", "false"),
                         ("maintenance.autoDetach", "false"))


def foreground_git_environment(environment):
    env = dict(environment)
    count = int(env.get("GIT_CONFIG_COUNT", 0))
    present = {(env.get(f"GIT_CONFIG_KEY_{index}"), env.get(f"GIT_CONFIG_VALUE_{index}")) for index in range(count)}
    for key, value in GIT_FOREGROUND_CONFIG:
        if (key, value) not in present:
            env[f"GIT_CONFIG_KEY_{count}"], env[f"GIT_CONFIG_VALUE_{count}"] = key, value
            count += 1
    env["GIT_CONFIG_COUNT"] = str(count)
    return env


def go_stage_environment(environment, workers, packages, race):
    env = dict(environment)
    env.setdefault("GO_TEST_P", str(len(packages)))
    if race:
        env.setdefault("GOMAXPROCS", str(max(2, workers // len(packages))))
        if (cap := race_worker_cap(packages)) is not None:
            for name in ("GOMAXPROCS", "GO_TEST_PARALLEL"):
                env[name] = str(min(int(env.get(name, cap)), cap))
    return env


def bounded_environment(environment, workers):
    env = dict(environment)
    per_process = int(env.get("GOMAXPROCS", 1))
    requested_packages = int(env.get("GO_TEST_P", workers))
    if per_process < 1 or requested_packages < 1:
        raise ValueError("GOMAXPROCS and GO_TEST_P must be positive")
    packages = min(requested_packages, max(1, workers // min(per_process, workers)))
    limits = {"GO_TEST_P": packages, "GO_TEST_PARALLEL": max(1, workers // packages),
              "GOMAXPROCS": max(1, workers // packages),
              "PW_VITEST_MAX_WORKERS": min(4, workers), "PW_FUZZ_WORKERS": packages,
              "CARGO_BUILD_JOBS": workers, "RUST_TEST_THREADS": workers}
    for name, limit in limits.items():
        value = int(env.get(name, limit))
        if value < 1:
            raise ValueError(f"{name} must be positive")
        env[name] = str(min(value, limit))
    options = go_flags(env)
    env["GOFLAGS"] = shlex.join([*options.without_p, f"-p={env['GO_TEST_P']}"])
    env["PW_TEST_WORKERS"] = str(workers)
    return env


def allocation(locks, workers, shared_locks=()):
    return {"locks": locks, "shared_locks": list(shared_locks), "workers": workers}


EXCLUSIVE = allocation(["*"], "all")


def allocated_resources(entry, *, workers=None):
    """Project the grant without scheduling hints or custody metadata."""
    actual_workers = entry["workers"] if workers is None else workers
    projected = allocation(entry["locks"], actual_workers, entry.get("shared_locks", ()))
    if entry.get("memory_floor_mib") is not None:
        projected["memory_floor_mib"] = entry["memory_floor_mib"]
    if entry.get("build_cache") is not None:
        projected["build_cache"] = entry["build_cache"]
    if workers is None or workers == entry.get("workers"):
        if entry.get("memory_mib") is not None:
            projected["memory_mib"] = entry["memory_mib"]
        if entry.get("memory_source") is not None:
            projected["memory_source"] = entry["memory_source"]
    return projected


def inherited_resources(entry):
    """Only the parent's live grant can bound a nested execution."""
    if (not isinstance(entry, dict) or not isinstance(entry.get("locks"), list)
            or not isinstance(entry.get("shared_locks", []), list)
            or type(entry.get("workers")) is not int or entry["workers"] < 1):
        raise ValueError("missing parent custody admission metadata")
    return allocated_resources(entry)


def admission_identity(entry):
    """Only the resource requirements identify interchangeable admissions."""
    identity = allocation(entry["locks"], entry["workers"], entry.get("shared_locks", ()))
    if "floor" in entry:
        identity["floor"] = entry["floor"]
    if entry.get("memory_floor_mib") is not None:
        identity["memory_floor_mib"] = entry["memory_floor_mib"]
    return identity


def profile(stage, catalog):
    name = ("go:bundled" if stage.get("bundled") else "go") if stage["kind"] == "go" else stage["name"]
    return catalog["resources"].get(name, EXCLUSIVE)


def demand(spec, requested):
    limit = capacity()
    workers = spec["workers"]
    if workers == "shared":
        workers = limit if dedicated_host() else max(1, limit // 2)
    elif workers == "quarter":
        workers = max(1, limit // 4)
    elif workers == "all":
        workers = limit
    ceiling = spec.get("ceiling")
    if ceiling is not None:
        workers = min(workers, ceiling)
    return min(requested, workers, limit)


def bounded_profile(spec, environment, flags):
    return phase_spec(spec, fixed=dedicated_host() or go_flags(environment, flags).fixed_width)


def stage_profile(queue, stage, catalog, requested, environment, packages=None):
    flags = [*stage.get("options", []), *stage.get("flags", [])]
    spec = bounded_profile(profile(stage, catalog), environment, flags)
    if "floor" not in spec or stage["kind"] != "go" or not packages:
        return spec
    workers = demand(spec, requested)
    env = bounded_environment(go_stage_environment(environment, workers, packages, False), workers)
    history = package_durations(queue, stage_key(stage))
    return phase_spec(spec, workers, packages=packages, bounds=env, durations=history)


_COMBINABLE_FIELDS = frozenset({
    "locks", "workers", "shared_locks", "progress",
    "browser_artifacts", "continuable", "floor", "ceiling", "build_cache",
})


def combine(specs):
    """One reservation covering several declarations: every lock, shared only where all holders share it."""
    unknown = sorted({key for spec in specs for key in spec if key not in _COMBINABLE_FIELDS})
    if unknown:
        raise ValueError(f"cannot combine resource field(s): {', '.join(unknown)}")
    locks = sorted({lock for spec in specs for lock in spec["locks"]})
    shared = [lock for lock in locks
              if all(lock in spec.get("shared_locks", []) for spec in specs if lock in spec["locks"])]
    limit = capacity()
    workers = max((demand(spec, limit) for spec in specs), default=limit)
    combined = allocation(locks, workers, shared)
    progress = next((spec["progress"] for spec in specs if "progress" in spec), None)
    if progress is not None:
        combined["progress"] = progress
    caches = sorted({cache for spec in specs for cache in entry_build_caches(spec)})
    if len(caches) == 1:
        combined["build_cache"] = caches[0]
    elif len(caches) > 1:
        combined["build_cache"] = caches
    return combined


def resource_conflict(left, right):
    common = set(left["locks"]).intersection(right["locks"])
    shared = set(left.get("shared_locks", [])).intersection(right.get("shared_locks", []))
    return "*" in left["locks"] or "*" in right["locks"] or bool(common - shared)


def order_of(entry):
    """Reservations and leases share one arrival order; tickets from the two sources do not compare."""
    if type(entry.get("order")) is int:
        return entry["order"]
    if entry.get("queued_at"):
        return int(entry["queued_at"] * 1e9)
    try:
        return int(entry["ticket"].split("-", 1)[0])
    except (KeyError, ValueError):
        return 0


def lease_operations(queue, held_reservations=()):
    """Admission held or awaited through a lease rather than a reservation file."""
    result = []
    for entry in queue.entries():
        kind = entry.get("kind")
        settling = entry.get("terminal_settlement", {}).get("state") in UNSETTLED
        if settling and entry.get("reservation") not in held_reservations and not (
                kind == "batch" and entry.get("phase") == "capture"):
            admission = entry.get("admission", {"workers": entry.get("workers", capacity()), "locks": ["*"]})
            result.append({**entry, **admission, "batch": entry["ticket"]})
        elif kind == "batch":
            if entry["state"] == "running" and entry.get("phase") == "capture":
                result.append({"ticket": entry["ticket"], "name": "Source capture", "workers": 1,
                               "state": "running", "locks": ["snapshot"], "batch": entry["ticket"],
                               "order": order_of(entry), "started_at": entry.get("started_at")})
        elif kind not in {"request", "invocation"}:
            # A lease that declares nothing holds, or awaits, the whole host.
            result.append({"ticket": entry["ticket"], "name": entry["name"], "state": entry["state"],
                           "workers": entry.get("workers", capacity()), "locks": ["*"],
                           "batch": entry["ticket"], "order": order_of(entry),
                           "started_at": entry.get("started_at")})
    return result


def entries(queue, lock_file):
    result = []
    for path in queue.root.glob("*.resource"):
        with path.open("r+") as lease:
            try:
                lock_file(lease, blocking=False)
            except BlockingIOError:
                try:
                    result.append(json.load(lease))
                except json.JSONDecodeError:
                    result.append({"ticket": path.stem, "name": "Unreadable resource reservation",
                                   "state": "running", "workers": capacity(), "locks": ["*"],
                                   "metadata_status": "unreadable"})
            else:
                try:
                    entry = json.load(lease)
                except json.JSONDecodeError:
                    path.unlink()
                    continue
                if retained(entry):
                    result.append(entry)
                else:
                    path.unlink()
    result.extend(lease_operations(queue, {entry["ticket"] for entry in result}))
    return sorted(result, key=lambda entry: (order_of(entry), entry["ticket"]))


def expected_end(entry, now):
    """A running operation that has outlived its estimate has no predictable end."""
    if entry.get("estimate") is None or not entry.get("started_at"):
        return None
    end = entry["started_at"] + entry["estimate"]
    return end if end > now else None


def shadow_start(waiter, running, now, *, capacity_limit=None,
                 memory_budget_mib=None, memory_charge_fn=None):
    """The earliest time the running work lets `waiter` start, or None when that cannot be predicted."""
    limit = capacity() if capacity_limit is None else capacity_limit
    start = now
    for entry in running:
        if resource_conflict(waiter, entry):
            end = expected_end(entry, now)
            if end is None:
                return None
            start = max(start, end)
    free = limit - sum(entry["workers"] for entry in running)
    check_mem = memory_budget_mib is not None and memory_charge_fn is not None
    waiter_mem = memory_charge_fn(waiter, minimum(waiter)) if check_mem else 0
    free_mem = (memory_budget_mib - sum(memory_charge_fn(entry, None) for entry in running)) if check_mem else 0
    if free >= minimum(waiter) and (not check_mem or free_mem >= waiter_mem):
        return start
    for entry in sorted(running, key=lambda item: expected_end(item, now) or float("inf")):
        end = expected_end(entry, now)
        if end is None:
            return None
        free += entry["workers"]
        if check_mem:
            free_mem += memory_charge_fn(entry, None)
        if free >= minimum(waiter) and (not check_mem or free_mem >= waiter_mem):
            return max(start, end)
    return None


def precedes(entry, candidate):
    """Work is ordered by when the request it serves arrived; a candidate without an arrival is last."""
    if entry["ticket"] == candidate["ticket"]:
        return False
    if "order" not in candidate:
        return True
    return (order_of(entry), entry["ticket"]) < (candidate["order"], candidate["ticket"])


def _conflict_lock(left, right):
    if "*" in left["locks"] or "*" in right["locks"]:
        return "*"
    common = set(left["locks"]).intersection(right["locks"])
    shared = set(left.get("shared_locks", [])).intersection(right.get("shared_locks", []))
    diff = sorted(common - shared)
    return diff[0] if diff else None


def lock_source(name, spec):
    """Classify the origin of a host-wide ('*') lock structurally without prose parsing."""
    if "*" not in spec.get("locks", ()):
        return None
    if name == "thinmint-exclusive":
        return "explicit_measurement"
    if isinstance(name, str) and name.startswith("thinmint-"):
        return "legacy"
    return "unknown_fallback"


def _entry_lock_source(entry):
    if entry.get("lock_source"):
        return entry["lock_source"]
    return lock_source(entry.get("name", ""), entry)


def explain_block(candidate, records, now=None, *, capacity_limit=None):
    """Structured admission check shared by execution and status. Returns None when admissible."""
    now = time.time() if now is None else now
    limit = capacity() if capacity_limit is None else capacity_limit
    candidate = allocated(candidate, records, limit)
    running = [entry for entry in records if entry["state"] == "running"]
    used = sum(entry["workers"] for entry in running)
    free = max(0, limit - used)
    for entry in running:
        if resource_conflict(candidate, entry):
            return {
                "kind": "lock",
                "reason": f"resource held by {entry['name']} ({entry['ticket']})",
                "blocking_ticket": entry["ticket"],
                "relevant_lock": _conflict_lock(candidate, entry),
                "lock_source": _entry_lock_source(entry),
            }
    if used + candidate["workers"] > limit:
        return {
            "kind": "capacity",
            "reason": "worker capacity",
            "required_workers": candidate["workers"],
            "free_workers": free,
        }
    estimate = candidate.get("estimate")
    for entry in sorted(records, key=lambda item: (order_of(item), item["ticket"])):
        if entry["state"] != "queued" or not precedes(entry, candidate):
            continue
        # Running work the waiter conflicts with must finish before it starts, freeing those workers.
        beside = sum(other["workers"] for other in running if not resource_conflict(entry, other))
        if not (resource_conflict(candidate, entry) or beside + entry["workers"] + candidate["workers"] > limit):
            continue
        start = shadow_start(entry, running, now, capacity_limit=limit)
        if estimate is None or start is None or now + estimate > start:
            detail = {
                "kind": "earlier_operation",
                "reason": f"earlier operation: {entry['name']} ({entry['ticket']})",
                "blocking_ticket": entry["ticket"],
                "earlier_operation": {"ticket": entry["ticket"], "name": entry["name"]},
                "required_workers": candidate["workers"],
                "free_workers": free,
            }
            lock = _conflict_lock(candidate, entry)
            if lock is not None:
                detail["relevant_lock"] = lock
                source = _entry_lock_source(entry)
                if source is not None:
                    detail["lock_source"] = source
            return detail
    return None


def blocked_reason(candidate, records, now=None, *, capacity_limit=None):
    """Admission is FIFO per conflict. Later work passes an earlier waiter it would delay only when its
    estimated completion falls before that waiter could start anyway."""
    detail = explain_block(candidate, records, now, capacity_limit=capacity_limit)
    return detail["reason"] if detail is not None else None


class Reservation:
    def __init__(self, queue, lock_file, batch, name, spec, requested, order=None, *,
                 flexible=False, metadata=None):
        """`order` is the arrival of the request this work serves; it defaults to now."""
        from verification_lifecycle.memory import host_memory_mib, operation_floor_mib, operation_memory_charge
        self.queue = queue
        self.lock_file = lock_file
        created = time.time_ns()
        profile_demand = demand(spec, requested)
        self.entry = {"ticket": f"{created:020d}-{uuid.uuid4().hex}",
                      "order": created if order is None else order, "batch": batch,
                      "name": name, **allocated_resources(spec, workers=profile_demand),
                      "requested_max": profile_demand,
                      "estimate": None if name == "thinmint" else estimate(read_history(queue), name),
                      "state": "queued", "pid": os.getpid(), "owner_identity": owner_identity(os.getpid())}
        if flexible and "floor" in spec:
            self.entry["floor"] = spec["floor"]
        floor_mib, _ = operation_floor_mib(self.entry)
        if floor_mib:
            self.entry["memory_floor_mib"] = floor_mib
        charge_mib, charge_source = operation_memory_charge(
            self.entry, profile_demand, memory_history=read_memory_peaks(queue),
            total_mib=host_memory_mib().get("total_mib"),
        )
        self.entry["memory_mib"] = charge_mib
        self.entry["memory_source"] = charge_source
        if is_build_operation(self.entry):
            self.entry["cold_build"] = is_cold_build(
                self.entry, warm_builds=read_warm_builds(queue),
                cache_present=cache_present_for(self.entry),
            )
        if metadata:
            for key in ("label", "scheduler_revision", "lock_source"):
                if metadata.get(key) is not None:
                    self.entry[key] = metadata[key]
        self.path = queue.root / (self.entry["ticket"] + ".resource")
        self.file = None
        self.peak_rss_mib = None
        self.unschedulable_reason = None

    def write(self):
        body = json.dumps(self.entry)
        body = body.ljust(max(len(body), os.fstat(self.file.fileno()).st_size))
        self.file.seek(0)
        self.file.write(body)
        self.file.flush()

    def __enter__(self):
        with self.queue.locked():
            self.file = self.path.open("x+")
            self.lock_file(self.file)
            if os.name != "nt":
                descriptor = fcntl.fcntl(self.file.fileno(), fcntl.F_DUPFD, 201)
                original = self.file
                self.file = os.fdopen(descriptor, "r+")
                original.close()
            self.write()
        return self

    def release_excess(self, remaining):
        """Lower only this running stage's worker count. Its locks and lease stay in force."""
        if not 0 < remaining < self.entry["workers"]:
            return
        from verification_lifecycle.memory import host_memory_mib, operation_memory_charge
        with self.queue.locked():
            if self.entry["state"] == "running" and "terminal_settlement" not in self.entry:
                self.entry["workers"] = remaining
                charge_mib, charge_source = operation_memory_charge(
                    {**self.entry, "state": "queued"}, remaining,
                    memory_history=read_memory_peaks(self.queue),
                    total_mib=host_memory_mib().get("total_mib"),
                )
                self.entry["memory_mib"] = charge_mib
                self.entry["memory_source"] = charge_source
                self.write()
                return {"at": time.time(), "workers": remaining}

    def try_acquire(self):
        """One admission attempt through the unified decision path; stays queued when blocked."""
        from verification_lifecycle.admission import decide_operation
        with self.queue.locked():
            records = entries(self.queue, self.lock_file)
            io_state = record_io_sample(self.queue, dedicated=dedicated_host())
            decision = decide_operation(
                self.entry, records, memory_history=read_memory_peaks(self.queue),
                io_state=io_state, warm_builds=read_warm_builds(self.queue),
            )
            blocker = decision["first_blocker"]
            self.entry["blocked_on"] = blocker["reason"] if blocker is not None else None
            if decision["admission_state"] == "unschedulable":
                self.entry["unschedulable"] = blocker
                self.write()
                raise UnschedulableError(blocker)
            if decision["admission_state"] == "admissible":
                workers = decision["planned_grant"]
                update = {"workers": workers}
                if workers != self.entry["workers"]:
                    update["estimate"] = None
                if decision.get("planned_memory_mib") is not None:
                    update["memory_mib"] = decision["planned_memory_mib"]
                    update["admitted_memory_mib"] = decision["planned_memory_mib"]
                if decision.get("memory_source") is not None:
                    update["memory_source"] = decision["memory_source"]
                self.entry.update(update, state="running", started_at=time.time(), blocked_on=None,
                                  admitted_workers=workers)
            self.write()
            return decision["admission_state"] == "admissible"

    def acquire(self, interested):
        """Interest is rechecked once admitted: the release that admitted this work may have answered the
        requests it served."""
        while interested():
            if self.try_acquire():
                return interested()
            time.sleep(0.1)
        return False

    def __exit__(self, *_):
        with self.queue.locked():
            # A surviving child keeps the reservation until its inherited fd closes.
            self.file.close()
            entries(self.queue, self.lock_file)
