"""Execute shared stages on one source snapshot and issue request-specific outcomes."""

import json
import contextlib
from concurrent.futures import ThreadPoolExecutor
import os
from pathlib import Path
import re
import signal
import statistics
import subprocess
import sys
import time
import threading

from ci_policy.timings import measured_packages, valid_seconds

from verification_batch import active_members, child_options, stop_child, write_lease
from verification_history import (estimate, package_durations, read_history, read_memory_peaks,
                                  record_duration, record_memory_peak, record_package_durations)
from verification_plan import catalog, digest_command, expand, flag_tags, resolve_request, stage_key, unscoped
from verification_resources import (Reservation, UnschedulableError, allocated_resources, bounded_environment, capacity,
                                    dedicated_host, demand, entries, go_stage_environment, order_of, profile, stage_profile)
from verification_health import identity
from verification_lifecycle.admission import (
    decide_operation,
    memory_context,
    memory_context_with_rss,
    ran_at_full_width,
    serial_phase_admission,
)
from verification_lifecycle.grants import limited_git
from verification_lifecycle.io_pressure import read_io_state, read_warm_builds, record_warm_builds
from verification_lifecycle.memory import RSS_SAMPLE_INTERVAL_SECONDS, process_tree_rss_mib
from verification_lifecycle.go_flags import go_flags
from verification_lifecycle.go_tiers import excluded_tier_tests, exclusion_notice, tier_tags
from verification_lifecycle import go_scratch, wait_advisory
from verification_lifecycle.package_workers import allocate
from verification_lifecycle.stage_events import StageEvents, read_events
from verification_lifecycle.terminal import TerminalSettlement
from verification_lifecycle.completion import Publisher
from verification_lifecycle.provenance import build_receipt, completion_notice
from verification_cache import Maintenance
from verification_results import GO_TERMINAL_ACTIONS
from verification_state import read_json, read_state, write_json

if os.name != "nt":
    from verification_lifecycle.run_lease import operation_temp, temp_environment

MAX_ADDED_PACKAGES = 16


def measured_durations(environment=os.environ):
    """Package seconds the hosted plan measured; every shard of one run reads the same values."""
    path = environment.get("PW_GO_TIMINGS")
    return json.loads(Path(path).read_text()) if path else {}


def package_order(packages, durations, *, sharded=False):
    """For sharded runs, start unmeasured packages first by name then measured longest first;
    for unsharded runs, give unknowns the selected packages' mean with measured work first on ties."""
    known = measured_packages(packages, durations)
    if sharded:
        return sorted(packages, key=lambda p: (p in known, -known.get(p, 0), p))
    unknown = statistics.mean(known.values()) if known else 0
    return sorted(packages, key=lambda p: (-known.get(p, unknown), p not in known, p))


def parse(shard):
    index, separator, count = shard.partition("/")
    if not (separator and index.isdigit() and count.isdigit() and 1 <= int(index) <= int(count)):
        raise ValueError(f"PW_GO_SHARD must be k/N with 1 <= k <= N, not {shard!r}")
    return int(index), int(count)


def deal_packages(packages, count, durations=None, loads=None):
    """The selection dealt into count shares, and each shard's load with its share added. Measured packages
    go longest first to the least loaded shard, counting the loads the shards already carry; unmeasured
    packages then deal evenly in lexical order without imputing a runtime."""
    packages = sorted(packages)
    known = measured_packages(packages, durations)
    measured = sorted((p for p in packages if p in known), key=lambda name: (-known[name], name))
    unmeasured = [p for p in packages if p not in known]
    loads = [0.0] * count if loads is None else list(loads)
    if len(loads) != count:
        raise ValueError(f"{len(loads)} shard loads cannot start a deal into {count} shards")
    unknowns = [0] * count
    shares = [[] for _ in range(count)]
    for package in measured:
        target = min(range(count), key=lambda k: (loads[k], len(shares[k]), k))
        shares[target].append(package)
        loads[target] += known[package]
    for package in unmeasured:
        target = min(range(count), key=lambda k: (unknowns[k], loads[k], len(shares[k]), k))
        shares[target].append(package)
        unknowns[target] += 1
    return [sorted(share) for share in shares], loads


def shard_packages(packages, shard, durations=None):
    """Shard k/N of the selection, dealt by itself."""
    if not shard:
        return packages
    index, count = parse(shard)
    return deal_packages(packages, count, durations)[0][index - 1]


def lane_share(packages, shard, durations, environment=os.environ):
    """This shard's share of one phase, balanced over the lane's phases so far. The lane names a file that
    holds the shards' loads before the phase; every shard deals from the same loads and adds the loads after
    it. Dealing the phase again starts from the same loads, so it selects the same packages."""
    path = environment.get("PW_GO_SHARD_LOADS")
    if not path:
        return shard_packages(packages, shard, durations)
    index, count = parse(shard)
    state = json.loads(Path(path).read_text())
    shares, after = deal_packages(packages, count, durations, state["before"])
    write_json(path, {**state, "after": after})
    return shares[index - 1]


def shared_peers(ready):
    first = ready[0]
    key = stage_key(first[1])
    packages = set(first[2])
    limit = len(packages) + MAX_ADDED_PACKAGES
    peers = [first]
    for candidate in ready[1:]:
        if stage_key(candidate[1]) != key:
            continue
        combined = packages.union(candidate[2])
        if first[1]["kind"] == "go" and len(combined) > limit:
            continue
        peers.append(candidate)
        packages = combined
    return peers


def json_stream(text):
    decoder, position = json.JSONDecoder(), 0
    while start := re.compile(r"\S").search(text, position):
        value, position = decoder.raw_decode(text, start.start())
        yield value


def list_arguments(stage):
    flags = []
    options = stage["options"]
    for index, option in enumerate(options):
        if option == "--tags":
            flags.append("-tags=" + options[index + 1])
        elif option == "--race":
            flags.append("-race")
    flags.extend(flag for flag in stage["flags"] if flag.partition("=")[0] in {"-tags", "-race"})
    return ["go", "list", "-json", *flags, *stage["packages"]]


def task_command(stage):
    # Fresh receipts require execution even when snapshot freshness records exist.
    return ["./task", "--force", *stage["arguments"]]


def resolve_go_packages(stage, records, *, shard="", measured=None, sharded_order=False):
    """Validate, exclude-filter, and optionally shard Go packages identically across all paths."""
    errors = [row for row in records if row.get("Error") or row.get("DepsErrors")]
    if not records or errors:
        raise ValueError(json.dumps(errors) if errors else "Go package listing returned no packages")
    exclude = stage.get("exclude") or ""
    packages = sorted({row["ImportPath"] for row in records
                       if not exclude or not re.search(exclude, row["ImportPath"])})
    if not packages:
        raise ValueError("package selection matched no packages")
    selected = lane_share(packages, shard, measured) if shard else packages
    if sharded_order:
        return package_order(selected, measured, sharded=True)
    return selected


def direct_packages(stage):
    """Resolve a direct invocation before partitioning, as shared admission does."""
    shard = os.environ.get("PW_GO_SHARD", "")
    if not shard and not stage.get("exclude"):
        return stage["packages"]
    result = subprocess.run(list_arguments(stage), cwd=Path(__file__).resolve().parents[1] / "lycaon",
                            text=True, capture_output=True, check=True)
    records = list(json_stream(result.stdout))
    measured = measured_durations() if shard else None
    selected = resolve_go_packages(stage, records, shard=shard, measured=measured, sharded_order=bool(shard))
    if shard:
        print("verification shard: " + json.dumps({"shard": shard, "packages": selected}), flush=True)
    return selected


def direct(names, cli, custody):
    """Execute the catalog for nested or exclusive invocations, honouring the same selection."""
    for stage in expand(names, cli):
        if stage["kind"] == "task":
            command = task_command(stage)
        else:
            packages = direct_packages(stage)
            if not packages:
                continue
            command = digest_command(stage, packages)
        code = run_direct(command, custody)
        if code:
            return code
    return 0


def run_direct(command, custody):
    child = subprocess.Popen(command, **child_options(custody))
    try:
        return child.wait()
    finally:
        stop_child(child)


class Executor:
    def __init__(self, queue, directory, custody):
        """`custody` holds the descriptors this process inherited for its stages: see inherited_custody."""
        self.queue = queue
        self.custody = tuple(custody)
        self.directory = Path(directory)
        self.plan = read_json(self.directory / "plan.json")
        self.requests = self.plan["requests"]
        self.members = self.plan["batch"]["members"]
        self.source = os.environ["PW_SOURCE_SNAPSHOT_COMMIT"]
        self.completion = Publisher(self.source, self.directory)
        self.tree = subprocess.check_output(["git", "rev-parse", "HEAD^{tree}"], text=True).strip()
        self.completed = {r["ticket"]: set() for r in self.requests}
        self.running = {r["ticket"]: set() for r in self.requests}
        self.evidence = {r["ticket"]: {} for r in self.requests}
        self.verdicts = {}
        self.deferred = set()
        self.finished = set()
        self.cache = {}
        self.continuations = {}
        self.selections = {}
        self.exclusions = {}
        self.stages = []
        self.started = time.time()
        self.stopping = threading.Event()
        self._terminated_signal = None
        self.sequence = 0
        self.progress = {}
        self.catalog = catalog()
        self.history = read_history(queue)
        self.memory_peaks = read_memory_peaks(queue)
        self.measured = measured_durations()
        self.cache_maintenance = Maintenance(queue, dict(os.environ))

    def is_stopping(self):
        if self._terminated_signal is not None:
            self.stopping.set()
            return True
        return self.stopping.is_set()

    def arrival(self, consumers):
        return min(order_of(request) for request in self.requests if request["ticket"] in consumers)

    def interested(self, consumers):
        return (self._terminated_signal is None and not self.stopping.is_set()
                and any(c not in self.finished for c in consumers)
                and bool(active_members(self.queue, consumers)))

    def run_command(self, command, log, consumers, env=None, cwd=None, errors=None, reservation=None,
                    go_stage=None):
        with contextlib.ExitStack() as files:
            if reservation is None:
                reservation = files.enter_context(Reservation(
                    self.queue, self.queue.lock_file, self.plan["batch"]["ticket"], log.stem,
                    serial_phase_admission(profile({"kind": "go"}, self.catalog)),
                    self.plan["batch"]["workers"], self.arrival(consumers)))
            interested = lambda: self.interested(consumers)
            try:
                if not reservation.acquire(interested):
                    log.touch()
                    if errors:
                        errors.touch()
                    return 130
            except UnschedulableError as error:
                reservation.unschedulable_reason = f"Unschedulable on this host: {error}"
                log.write_text(reservation.unschedulable_reason + "\n", encoding="utf-8")
                if errors:
                    errors.touch()
                return -2
            workers = reservation.entry["workers"]
            if go_stage is not None:
                packages, durations, race, flags = go_stage
                env = allocate(env, workers, packages, durations, race, flags)
                env = go_stage_environment(env, workers, packages, race)
            env = bounded_environment(env or os.environ, workers)
            if "floor" in reservation.entry or workers == 1:
                env = limited_git(env)
            env["PW_TEST_RESOURCE_FD"] = str(reservation.file.fileno())
            descriptors = (*self.custody, reservation.file.fileno())
            if os.name != "nt":
                temp, temp_lease = files.enter_context(operation_temp("stage"))
                env = temp_environment(env, temp)
                descriptors = (*descriptors, temp_lease)
            options = child_options(descriptors)
            output = files.enter_context(log.open("wb"))
            error_output = files.enter_context(errors.open("wb")) if errors else subprocess.STDOUT
            child = None
            spawn_error = None
            cleanup_blocked = False
            terminal = False
            cancelled = False
            try:
                with self.queue.locked():
                    if self._terminated_signal is not None or self.stopping.is_set():
                        cancelled = True
                    else:
                        if "PW_TEST_PACKAGE_STARTS" in env or "PW_TEST_NESTED_PACKAGE_STARTS" in env:
                            stage_origin = time.monotonic()
                            env["PW_TEST_STAGE_STARTED_MONOTONIC"] = repr(stage_origin)
                            reservation.entry["started_monotonic"] = stage_origin
                        try:
                            child = subprocess.Popen(command, stdout=output, stderr=error_output,
                                                     cwd=cwd, env=env, **options)
                        except OSError as error:
                            spawn_error = error
                        else:
                            reservation.entry["child_pid"] = child.pid
                            reservation.entry["child_identity"] = identity(child.pid)
                            reservation.entry["activity_paths"] = [str(path) for path in
                                (log, errors, env.get("PW_TEST_STAGE_RAW"), env.get("PW_TEST_STAGE_RESULT"),
                                 env.get("PW_TEST_STAGE_EVENTS"), env.get("PW_TEST_STAGE_PROGRESS")) if path]
                            reservation.write()
                            self.operation_pid(log.stem, child.pid)
                if spawn_error is not None:
                    message = f"test execution: failed to start {command[0]}: {spawn_error}\n".encode("utf-8", errors="replace")
                    stream = error_output if errors else output
                    stream.write(message)
                    stream.flush()
                    return -1
                if not cancelled:
                    peak_rss = None
                    last_rss_at = 0.0
                    while child.poll() is None:
                        if not interested():
                            stop_child(child)
                            cancelled = True
                            break
                        now_mono = time.monotonic()
                        if now_mono - last_rss_at >= RSS_SAMPLE_INTERVAL_SECONDS:
                            sample = process_tree_rss_mib(child.pid)
                            if sample is not None:
                                peak_rss = sample if peak_rss is None else max(peak_rss, sample)
                                reservation.record_rss(sample)
                            last_rss_at = now_mono
                        time.sleep(0.1)
                    code = child.wait()
                    terminal = True
                    reservation.peak_rss_mib = peak_rss
            finally:
                if child is not None:
                    stop_child(child)
                    if terminal:
                        cleanup_blocked = TerminalSettlement(self.queue, reservation, child).finish()
                    with self.queue.locked():
                        self.operation_pid(log.stem, None)
            return -1 if cleanup_blocked else (130 if cancelled else code)

    def operation_pid(self, name, pid):
        path = self.queue.root / (self.plan["batch"]["ticket"] + ".lease")
        with path.open("r+") as lease:
            entry = json.load(lease)
            pids = entry.setdefault("operation_pids", {})
            if pid is None:
                pids.pop(name, None)
            else:
                pids[name] = pid
            write_lease(lease, entry)

    def packages(self, stage, request_id):
        key = json.dumps(stage, sort_keys=True)
        if key not in self.selections:
            log = self.directory / f"selection-{len(self.selections)}.json"
            errors = log.with_suffix(".log")
            code = self.run_command(list_arguments(stage), log, [request_id], cwd="lycaon", errors=errors)
            text = log.read_text(errors="replace")
            if code:
                raise ValueError(f"Package selection failed (exit {code}); {errors}\n{errors.read_text(errors='replace')}")
            try:
                records = list(json_stream(text))
                packages = resolve_go_packages(stage, records, shard=os.environ.get("PW_GO_SHARD", ""),
                                               measured=self.measured)
            except (KeyError, ValueError, TypeError) as error:
                raise ValueError(f"Invalid package selection; {log}: {error}") from error
            self.selections[key] = packages
            excluded = excluded_tier_tests(records, tier_tags(self.catalog),
                                           flag_tags(stage["options"], stage["flags"]))
            self.exclusions[key] = {p: entry for p, entry in excluded.items() if p in packages}
        return self.selections[key]

    def ordered_evidence(self, ticket):
        return [self.evidence[ticket][index] for index in sorted(self.evidence[ticket])]

    def receipt(self, request, status, code, reason=None):
        ticket = request["ticket"]
        unverified = [stage["name"] for index, stage in enumerate(request["plan"]["stages"])
                      if index not in self.completed[ticket] and index not in self.evidence[ticket]]
        value = build_receipt(request, self.directory.name, self.source, self.tree, status, code, self.started,
                              self.ordered_evidence(ticket), unverified, self.stages, self.catalog,
                              self.selections, Path.cwd(), reason=reason)
        write_json(self.directory / (ticket + ".json"), value)
        self.completion.receipt(value)
        self.finished.add(ticket)
        print(completion_notice(value, self.directory / (ticket + ".json")), flush=True)
        tiers = tier_tags(self.catalog)
        for evidence in value["evidence"]:
            if evidence.get("excluded_tests"):
                print(exclusion_notice(evidence["stage"], evidence["excluded_tests"], tiers, catalog=self.catalog), flush=True)

    def settle(self, request, index, stage, packages, results, failed):
        ticket = request["ticket"]
        self.evidence[ticket][index] = {"stage": stage["name"], "packages": packages if stage["kind"] == "go" else [],
                                        "results": results}
        excluded = self.exclusions.get(json.dumps(stage, sort_keys=True))
        if excluded:
            self.evidence[ticket][index]["excluded_tests"] = excluded
        if not failed:
            self.completed[ticket].add(index)
        write_json(self.directory / (ticket + ".progress.json"),
                   {"completed": sorted(self.completed[ticket]), "evidence": self.ordered_evidence(ticket)})

    def ready(self):
        """Every stage of every request that is neither settled nor running. A gate's stages are
        independent; resource declarations decide what may overlap."""
        live = active_members(self.queue, self.members)
        ready = []
        for request in self.requests:
            ticket = request["ticket"]
            if ticket in self.finished:
                continue
            if ticket not in live:
                record = read_state(self.directory / (ticket + ".cancelled.json"))
                self.receipt(request, "cancelled", 130, record.get("reason"))
                continue
            waiting = []
            keep_going = request["plan"].get("keep_going")
            for index, stage in enumerate(request["plan"]["stages"]):
                if index in self.completed[ticket] or index in self.running[ticket] or index in self.evidence[ticket]:
                    continue
                try:
                    packages = self.packages(stage, ticket) if stage["kind"] == "go" else ["task"]
                except ValueError as error:
                    self.receipt(request, "unverified", 2, str(error))
                    break
                cached = self.cache.get(stage_key(stage), {})
                results = {p: cached[p] for p in packages if p in cached}
                unpassed = [r for r in results.values() if r["status"] != "passed"]
                complete = keep_going or stage.get("report_all_failures")
                if (unpassed and not complete) or len(results) == len(packages):
                    self.settle(request, index, stage, packages, results, unpassed)
                    if unpassed:
                        self.record_verdict(ticket, unpassed)
                        if not keep_going and not self.collecting(request):
                            break
                    continue
                waiting.append((request, stage, [p for p in packages if p not in cached], index))
            if ticket in self.finished:
                continue
            verdict = self.verdicts.get(ticket)
            if verdict and not self.collecting(request) and not (keep_going and waiting):
                self.receipt(request, verdict["status"], verdict["exit_code"])
                continue
            if not verdict and not waiting and not self.running[ticket]:
                self.receipt(request, "passed", 0)
                continue
            if keep_going or (not verdict and ticket not in self.deferred):
                ready.extend(waiting)
        return ready

    def collecting(self, request):
        """Whether a failure waits for more evidence: the request keeps going until every stage settles, or
        a running stage it needs declares that it reports every package."""
        ticket, stages = request["ticket"], request["plan"]["stages"]
        running = [stages[index] for index in self.running[ticket]]
        return bool(any(stage.get("report_all_failures") for stage in running)
                    or (request["plan"].get("keep_going") and running))

    def record_verdict(self, ticket, unpassed):
        """A known failure outranks an unverified stage, so a later interruption cannot soften the verdict."""
        current = self.verdicts.get(ticket)
        if current is None or current["status"] != "failed":
            self.verdicts[ticket] = next((r for r in unpassed if r["status"] == "failed"), unpassed[0])

    def priority(self, item):
        """Longest expected stage first; an unmeasured stage may be the longest, so it leads."""
        request, stage, _, index = item
        expected = estimate(self.history, stage["name"])
        return (-(float("inf") if expected is None else expected), self.requests.index(request), index)

    def candidate(self, request, stage, packages):
        requested = self.plan["batch"]["workers"]
        spec = stage_profile(self.queue, stage, self.catalog, requested, os.environ, packages)
        workers = demand(spec, requested)
        return {"ticket": "~", "name": stage["name"], "state": "queued",
                **allocated_resources(spec, workers=workers, repo_root=self.plan["batch"].get("source"),
                                      environment=os.environ),
                "estimate": estimate(self.history, stage["name"]),
                "floor": spec.get("floor", workers), "order": order_of(request)}

    def start_stage(self, peers, stage_id, pool, active_reservations=None):
        _, first, _, _ = peers[0]
        key = stage_key(first)
        packages = sorted({p for _, _, ps, _ in peers for p in ps})
        consumers = [r["ticket"] for r, _, _, _ in peers]
        log = self.directory / (stage_id + ".log")
        result_path = self.directory / (stage_id + ".json")
        raw = self.directory / (stage_id + "-go.json")
        events = self.directory / (stage_id + "-events.jsonl")
        go_stage = None
        planned = None
        measured_names = None
        if first["kind"] == "go":
            # This host's history takes precedence over hosted measurements.
            durations = measured_packages(packages, {**self.measured, **package_durations(self.queue, key)})
            flags = [*first["options"], *first["flags"]]
            go_stage = packages, durations, go_flags(os.environ, flags).race, flags
            planned = package_order(packages, durations, sharded=bool(os.environ.get("PW_GO_SHARD")))
            measured_names = sorted(durations)
            command = digest_command(first, planned)
        else:
            command = task_command(first)
        spec = stage_profile(self.queue, first, self.catalog, self.plan["batch"]["workers"], os.environ, packages)
        env = {k: v for k, v in os.environ.items()
               if k not in {"PW_TEST_STAGE_RESULT", "PW_TEST_STAGE_RAW", "PW_TEST_STAGE_EVENTS",
                            "PW_TEST_STAGE_PROGRESS", "PW_TEST_STAGE_CONTINUATION", "PW_TEST_STAGE_CONTINUE_STATE",
                            "PW_TEST_PACKAGE_STARTS", "PW_TEST_STAGE_STARTED_MONOTONIC",
                            "PW_TEST_NESTED_STAGE_EVENTS", "PW_TEST_NESTED_STAGE_RAW",
                            "PW_TEST_NESTED_PACKAGE_STARTS", "PW_TEST_NESTED_PACKAGES"}}
        if spec.get("progress"):
            env["PW_TEST_STAGE_PROGRESS"] = str(self.directory / (stage_id + "-progress.log"))
        artifacts = None
        if spec.get("browser_artifacts"):
            artifacts = str(self.directory / (stage_id + "-browser"))
            env.setdefault("LYCAON_E2E_OUTPUT_DIR", artifacts)
            artifacts = env["LYCAON_E2E_OUTPUT_DIR"]
        watcher = StageEvents(events, raw, packages if first["kind"] == "go" else ())
        prior = None
        continuation_path = None
        if first["kind"] == "go":
            env[go_scratch.POLICY] = go_scratch.stage_scratch(self.catalog["go"], peers)
            if not go_flags(env, flags).fixed_width:
                env["PW_TEST_PACKAGE_STARTS"] = str(watcher.paths["starts"])
            env.update(PW_TEST_STAGE_RESULT=str(result_path), PW_TEST_STAGE_RAW=str(raw),
                       PW_TEST_STAGE_EVENTS=str(events), PW_TEST_STAGE_ID=stage_id,
                       PW_TEST_BATCH_DIRECTORY=str(self.directory))
        else:
            prior = self.continuations.pop(key, None)
            if prior is not None:
                env["PW_TEST_STAGE_CONTINUE_STATE"] = str(prior["path"])
            elif spec.get("continuable") and not go_flags(env).fixed_width:
                continuation_path = self.directory / (stage_id + "-continue.json")
                env["PW_TEST_STAGE_CONTINUATION"] = str(continuation_path)
            if not go_flags(env).fixed_width:
                env["PW_TEST_NESTED_PACKAGE_STARTS"] = str(watcher.paths["starts"])
            env.update(PW_TEST_NESTED_STAGE_RAW=str(raw), PW_TEST_NESTED_STAGE_EVENTS=str(events),
                       PW_TEST_STAGE_ID=stage_id, PW_TEST_BATCH_DIRECTORY=str(self.directory))
        names = sorted({s["name"] for _, s, _, _ in peers})
        print(f"test execution: {stage_id}: {', '.join(names)} ({len(consumers)} requests); log {log}", flush=True)
        queued_at = time.time()
        reservation = Reservation(self.queue, self.queue.lock_file, self.plan["batch"]["ticket"],
                                  ", ".join(names), spec, self.plan["batch"]["workers"],
                                  self.arrival(consumers), flexible=True,
                                  repo_root=self.plan["batch"].get("source"), environment=env)
        reservation.__enter__()
        if active_reservations is not None:
            active_reservations.add(reservation)
        try:
            future = pool.submit(self.run_command, command, log, consumers, env=env, reservation=reservation,
                                 go_stage=go_stage)
        except BaseException:
            if active_reservations is not None:
                active_reservations.discard(reservation)
            reservation.__exit__(None, None, None)
            raise
        for request, _, _, index in peers:
            self.running[request["ticket"]].add(index)
        result = {"stage_id": stage_id, "names": names, "command": command, "consumers": consumers,
                  "queued_at": queued_at, "log": str(log), **allocated_resources(reservation.entry)}
        if artifacts is not None:
            result["artifacts"] = artifacts
        job = {"future": future, "first": first, "key": key, "packages": packages, "reservation": reservation,
               "result_path": result_path, "result": result, "events_path": events, "events": watcher,
               "needs": [(request, index, stage, needed) for request, stage, needed, index in peers]}
        if first["kind"] == "go":
            job["failures"] = {}
            job["planned_packages"] = planned
            job["measured_packages"] = measured_names
        if continuation_path is not None:
            job["continuation_path"] = continuation_path
        if prior is not None:
            job["continued_from"] = prior
        return job

    def publish_wait_advisories(self, job):
        if "events" not in job:
            return
        records = job["events"].wait_advisories()
        if not records:
            return
        stage_progress = self.progress.get(job["result"]["stage_id"])
        for record in records:
            print(wait_advisory.format_progress_line(record), flush=True)
            if stage_progress is not None:
                items = stage_progress.setdefault("wait_advisories", [])
                if len(items) < wait_advisory.MAX_STAGE_ADVISORIES:
                    items.append(record)

    def early_failures(self, job):
        """A request whose package already failed has its answer and stops waiting on the rest of the stage;
        the stage continues only for requests still interested in it."""
        if "events" not in job:
            return
        fresh = job["events"].failures()
        remaining = job["events"].tail.bound()
        if remaining is not None:
            change = job["reservation"].release_excess(remaining)
            if change is not None:
                job["result"].setdefault("released", []).append(change)
        if "failures" not in job:
            return
        job["failures"].update(fresh)
        failures = job["failures"]
        if not failures:
            return
        stage_id = job["result"]["stage_id"]
        for package in sorted(fresh):
            print(f"test execution: {stage_id}: {package} failed", flush=True)
        for request, index, stage, needed in job["needs"]:
            ticket = request["ticket"]
            failed = [p for p in needed if p in failures]
            if ticket in self.finished or not failed:
                continue
            if self.collecting(request):
                self.deferred.add(ticket)
                continue
            results = {p: {"status": "failed", "exit_code": 1, "stage_id": stage_id, "log": job["result"]["log"],
                           "raw": str(job["events"].paths["raw"]), **failures[p]} for p in failed}
            self.running[ticket].discard(index)
            self.settle(request, index, stage, self.packages(stage, ticket), results, True)
            self.receipt(request, "failed", 1,
                         f"{', '.join(failed)} failed in {stage_id} before the stage finished")

    def finish_stage(self, job, active_reservations=None):
        """Results publish and the requests they settle are answered before the stage's reservation releases,
        so work waiting on its resources sees which requests no longer need it."""
        try:
            self.publish_stage(job)
            self.ready()
        finally:
            if active_reservations is not None:
                active_reservations.discard(job["reservation"])
            job["reservation"].__exit__(None, None, None)

    def publish_stage(self, job):
        first, key, packages = job["first"], job["key"], job["packages"]
        result, result_path = job["result"], job["result_path"]
        consumers, stage_id, log = result["consumers"], result["stage_id"], Path(result["log"])
        code = job["future"].result()
        result.update(exit_code=code, finished_at=time.time())
        if "started_at" in job["reservation"].entry:
            result["started_at"] = job["reservation"].entry["started_at"]
            result["workers"] = job["reservation"].entry["admitted_workers"]
            if "admitted_memory_mib" in job["reservation"].entry:
                result["memory_mib"] = job["reservation"].entry["admitted_memory_mib"]
            admitted_source = job["reservation"].entry.get("admitted_memory_source",
                                                           job["reservation"].entry.get("memory_source"))
            if admitted_source is not None:
                result["memory_source"] = admitted_source
            if "started_monotonic" in job["reservation"].entry:
                result["started_monotonic"] = job["reservation"].entry["started_monotonic"]
        for request, index, _, _ in job["needs"]:
            self.running[request["ticket"]].discard(index)
        print(log.read_text(errors="replace"), end="", flush=True)
        prior = job.get("continued_from")
        if prior is not None and "started_at" in result:
            result["continued_from"] = prior["stage_id"]
            result["continuation_wait"] = round(max(0.0, result["started_at"] - prior["finished_at"]), 3)
        full_width = ran_at_full_width(job["reservation"].entry)
        prior_full_width = bool(prior.get("full_width", True)) if prior is not None else True
        continuation_path = job.get("continuation_path")
        stage_peak = getattr(job["reservation"], "peak_rss_mib", None)
        if type(stage_peak) not in (int, float):
            stage_peak = None
        if prior is not None:
            prior_peak = prior.get("peak_rss_mib")
            combined_peak = (
                max(prior_peak, stage_peak)
                if type(prior_peak) in (int, float) and stage_peak is not None
                else None
            )
        else:
            combined_peak = stage_peak
        if first["kind"] == "task" and continuation_path is not None and continuation_path.exists() and code == 0:
            try:
                valid_state = isinstance(json.loads(continuation_path.read_text(encoding="utf-8")), dict)
            except (OSError, ValueError):
                valid_state = False
            if valid_state:
                result["continued"] = True
                if self.interested(consumers):
                    elapsed = ((result["finished_at"] - result["started_at"]) if "started_at" in result else 0.0) + (
                        prior["elapsed"] if prior is not None else 0.0
                    )
                    self.continuations[key] = {"path": continuation_path, "stage_id": stage_id, "log": str(log),
                                               "elapsed": elapsed, "finished_at": result["finished_at"],
                                               "full_width": full_width and prior_full_width,
                                               "peak_rss_mib": combined_peak}
                self.stages.append(result)
                write_json(self.directory / "stages.json", self.stages)
                return
            code = 1
            result["exit_code"] = 1
        if code == 0 and "started_at" in result and unscoped(first) and full_width and prior_full_width:
            elapsed = (result["finished_at"] - result["started_at"]) + (prior["elapsed"] if prior is not None else 0.0)
            record_duration(self.queue, result["names"], elapsed)
            if combined_peak is not None:
                record_memory_peak(
                    self.queue, ", ".join(result["names"]), sys.platform,
                    result["workers"], combined_peak,
                )
        if code == 0:
            record_warm_builds(self.queue, job["reservation"].entry)
        if code == 130 and all(c in self.finished for c in consumers):
            self.stages.append(result)
            write_json(self.directory / "stages.json", self.stages)
            return
        cache = self.cache.setdefault(key, {})
        unschedulable_reason = getattr(job["reservation"], "unschedulable_reason", None)
        if isinstance(unschedulable_reason, str) and unschedulable_reason:
            if first["kind"] == "task":
                cache["task"] = {"status": "unverified", "exit_code": 2, "stage_id": stage_id,
                                 "log": str(log), "reason": unschedulable_reason}
            else:
                for package in packages:
                    cache[package] = {"status": "unverified", "exit_code": 2, "stage_id": stage_id,
                                      "log": str(log), "reason": unschedulable_reason}
            self.history = read_history(self.queue)
            self.memory_peaks = read_memory_peaks(self.queue)
            self.stages.append(result)
            write_json(self.directory / "stages.json", self.stages)
            return
        if first["kind"] == "task":
            status = "passed" if code == 0 else ("unverified" if code < 0 or code in {130, 143} else "failed")
            cache["task"] = {"status": status, "exit_code": 2 if status == "unverified" else code,
                             "stage_id": stage_id, "log": str(log)}
            if prior is not None:
                cache["task"]["prior_stage_ids"] = [prior["stage_id"]]
                cache["task"]["prior_logs"] = [prior["log"]]
            if "artifacts" in result:
                cache["task"]["artifacts"] = result["artifacts"]
                print(f"test execution: browser artifacts: {result['artifacts']}", flush=True)
        else:
            report = read_json(result_path) if result_path.exists() else {}
            expected_code = 0 if report.get("process_exit_code") == report.get("digest_exit_code") == 0 else 1
            valid = report.get("completed", False) and code == expected_code
            outcomes = read_events(job["events_path"])
            failures = {**job["failures"], **job["events"].failures()}
            for package in packages:
                action = report.get("packages", {}).get(package)
                status = "unverified" if not valid or action not in GO_TERMINAL_ACTIONS else (
                    "failed" if action == "fail" else "passed")
                if package in failures:
                    status = "failed"
                entry = {"status": status, "exit_code": {"passed": 0, "failed": 1, "unverified": 2}[status],
                         "stage_id": stage_id, "log": str(log), "report": str(result_path),
                         **failures.get(package, {})}
                for field in ("memory", "scratch"):
                    if isinstance(outcomes.get(package, {}).get(field), dict):
                        entry[field] = outcomes[package][field]
                cache[package] = entry
            scans = [outcomes[p]["child_scan_seconds"] for p in packages if "child_scan_seconds" in outcomes.get(p, {})]
            if scans:
                print(f"test execution: {stage_id}: child process scans took {sum(scans):.1f} s over "
                      f"{len(scans)} packages", flush=True)
            if full_width:
                record_package_durations(self.queue, key, outcomes)
            result["packages"] = packages
            if "planned_packages" in job:
                result["planned_packages"] = job["planned_packages"]
            if "measured_packages" in job:
                result["measured_packages"] = job["measured_packages"]
            result["child_scan_seconds"] = round(sum(scans), 3)
        self.history = read_history(self.queue)
        self.memory_peaks = read_memory_peaks(self.queue)
        self.stages.append(result)
        write_json(self.directory / "stages.json", self.stages)

    def run(self):
        self._terminated_signal = None
        previous_sigterm = None
        if hasattr(signal, "SIGTERM") and threading.current_thread() is threading.main_thread():
            def handle_sigterm(signum, _frame):
                if self._terminated_signal is None:
                    self._terminated_signal = signum
            previous_sigterm = signal.signal(signal.SIGTERM, handle_sigterm)
        try:
            try:
                subprocess.run(["git", "update-ref", "refs/verification/batches/" + self.directory.name, self.source], check=True)
                # The stamp is taken in the checkout, not the snapshot, so later edits there are observable.
                from verification_advisories import source_stamp
                write_json(self.directory / "source.json", {"source_commit": self.source, "source_tree": self.tree,
                           "source_stamp": source_stamp(self.plan["batch"]["source"])})
                with self.queue.locked():
                    path = self.queue.root / (self.plan["batch"]["ticket"] + ".lease")
                    with path.open("r+") as lease:
                        entry = json.load(lease)
                        entry["phase"] = "execution"
                        write_lease(lease, entry)
                if self.is_stopping():
                    return 128 + self._terminated_signal
                from verification_lifecycle.worktree_inputs import verify_request_inputs
                for request in self.requests:
                    try:
                        request["plan"]["stages"] = resolve_request(request)
                        verify_request_inputs(Path.cwd(), request, self.catalog)
                    except (OSError, ValueError) as error:
                        self.receipt(request, "unverified", 2, f"Cannot resolve the request on the captured source: {error}")
                write_json(self.directory / "resolved-plan.json", self.requests)
                self.run_stages()
            finally:
                for request in self.requests:
                    if request["ticket"] not in self.finished:
                        self.receipt(request, "unverified", 2, "Batch execution interrupted")
            if self._terminated_signal is not None:
                self.stopping.set()
                return 128 + self._terminated_signal
            write_json(self.directory / "summary.json", {"requests": len(self.requests), "executions": len(self.stages),
                       "requested_stages": sum(len(r["plan"]["stages"]) for r in self.requests),
                       "source_commit": self.source, "source_tree": self.tree,
                       "started_at": self.started, "finished_at": time.time()})
            code = 0 if all(read_json(self.directory / (r["ticket"] + ".json"))["exit_code"] == 0 for r in self.requests) else 1
            self.completion.finish(code)
            return code
        finally:
            if previous_sigterm is not None:
                signal.signal(signal.SIGTERM, previous_sigterm)

    def next_stages(self, ready, pending):
        """Stages to start now, longest first. A batch keeps at most one reservation waiting, so one large
        gate cannot queue ahead of every other batch; while it waits, stages admissible at once still start."""
        ready = sorted((item for item in ready if stage_key(item[1]) not in pending), key=self.priority)
        if not ready:
            return []
        waiting = any(job["reservation"].entry["state"] == "queued" for job in pending.values())
        base_ctx = memory_context()
        with self.queue.locked():
            records = entries(self.queue, self.queue.lock_file)
            io_state = read_io_state(self.queue, dedicated=dedicated_host())
            warm_builds = read_warm_builds(self.queue)
        chosen, taken = [], set()
        cap = capacity()
        for item in ready:
            key = stage_key(item[1])
            if key in taken:
                continue
            exclusive = "*" in profile(item[1], self.catalog)["locks"]
            if exclusive and (pending or chosen):
                break
            peers = shared_peers([item, *(other for other in ready if other is not item)])
            packages = sorted({p for _, _, ps, _ in peers for p in ps})
            candidate = self.candidate(item[0], item[1], packages)
            decision = decide_operation(
                candidate, records, capacity_limit=cap,
                memory_history=self.memory_peaks,
                mem_ctx=memory_context_with_rss(base_ctx, records),
                io_state=io_state, warm_builds=warm_builds,
            )
            admissible = decision["admission_state"] == "admissible"
            unschedulable = decision["admission_state"] == "unschedulable"
            if waiting and not admissible and not unschedulable:
                continue
            chosen.append(peers)
            taken.add(key)
            if exclusive or len(pending) + len(chosen) >= cap:
                break
            if admissible:
                # Later candidates in this pass see the capacity, memory, and locks this stage will hold.
                speculative = {**candidate, "workers": decision["planned_grant"],
                               "memory_mib": decision["planned_memory_mib"],
                               "memory_source": decision["memory_source"],
                               "ticket": f"~{key}", "state": "running",
                               "started_at": time.time()}
                if isinstance(decision.get("cold_build"), bool):
                    speculative["cold_build"] = decision["cold_build"]
                records = [*records, speculative]
            elif not unschedulable:
                waiting = True
        return chosen

    def run_stages(self):
        pending = {}
        active_reservations = set()
        pool = ThreadPoolExecutor(max_workers=capacity())
        # Off the scheduler thread, which alone reaps stages, so a trim never delays reaping.
        trimmer = ThreadPoolExecutor(max_workers=1)
        trimming = []
        def maintain():
            if not trimming or trimming[0].done():
                trimming[:] = [trimmer.submit(self.cache_maintenance.run)]
        try:
            maintain()
            # Early package discovery keeps asynchronous stage dispatch from blocking.
            for request in self.requests:
                for stage in request["plan"]["stages"]:
                    if stage["kind"] == "go" and request["ticket"] not in self.finished:
                        try:
                            self.packages(stage, request["ticket"])
                        except ValueError as error:
                            self.receipt(request, "unverified", 2, str(error))
            while not self.is_stopping() and (len(self.finished) < len(self.requests) or pending):
                completed = False
                for key, job in list(pending.items()):
                    if job["future"].done():
                        self.finish_stage(job, active_reservations)
                        del pending[key]
                        self.progress.pop(job["result"]["stage_id"])
                        completed = True
                    else:
                        self.publish_wait_advisories(job)
                        self.early_failures(job)
                if completed:
                    maintain()
                for peers in ([] if self.is_stopping() else self.next_stages(self.ready(), pending)):
                    self.sequence += 1
                    stage_id = f"stage-{self.sequence:03d}"
                    self.progress[stage_id] = {"names": sorted({s["name"] for _, s, _, _ in peers}),
                                               "consumers": [r["ticket"] for r, _, _, _ in peers]}
                    job = self.start_stage(peers, stage_id, pool, active_reservations)
                    pending[job["key"]] = job
                write_json(self.directory / "progress.json", {"stages": self.progress,
                    "source_commit": self.source, "source_tree": self.tree, "executor_pid": os.getpid()})
                if pending and not self.is_stopping():
                    time.sleep(0.05)
                    self.is_stopping()
        finally:
            self.stopping.set()
            pool.shutdown(wait=True)
            for reservation in list(active_reservations):
                active_reservations.discard(reservation)
                reservation.__exit__(None, None, None)
            trimmer.shutdown(wait=True)
