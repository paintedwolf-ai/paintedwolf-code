#!/usr/bin/env python3
"""Coordinate local verification across checkouts and agents."""

import argparse
import contextlib
import fnmatch
import json
import os
import re
from pathlib import Path
import shlex
import signal
import subprocess
import sys
import tempfile
import time
import uuid

from verification_advisories import admission_notice
from verification_lifecycle.admission import (
    check_schedulable,
    decide_operation,
    memory_context,
    memory_context_with_rss,
    ran_at_full_width,
)
from verification_lifecycle.go_flags import go_flags
from verification_lifecycle.package_workers import GO_CONCURRENCY_ENV_VARS
from verification_lifecycle.terminal import TerminalSettlement, retained
from artifact_paths import run_root, user_cache_base
from verification_history import read_memory_peaks, record_duration, record_memory_peak
from verification_lifecycle.io_pressure import read_warm_builds, record_io_sample, record_warm_builds
from verification_lifecycle.memory import RSS_SAMPLE_INTERVAL_SECONDS, process_tree_rss_mib
from verification_resources import (EXCLUSIVE, Reservation, UnschedulableError, admission_identity,
                                    bounded_environment, demand, foreground_git_environment,
                                    inherited_resources, order_of, worker_budget)
from verification_health import identity, owner_identity, report, SAMPLE_SECONDS

if os.name == "nt":
    import msvcrt
else:
    import fcntl
    from verification_lifecycle.run_lease import operation_temp, temp_environment


def lock_file(file, blocking=True):
    if os.name != "nt":
        fcntl.flock(file, fcntl.LOCK_EX | (0 if blocking else fcntl.LOCK_NB))
        return
    # Lock beyond the metadata so status readers can inspect an active lease.
    position = file.tell()
    file.seek(1 << 30)
    try:
        while True:
            try:
                msvcrt.locking(file.fileno(), msvcrt.LK_NBLCK, 1)
                return
            except OSError as error:
                if not blocking:
                    raise BlockingIOError() from error
                time.sleep(0.05)
    finally:
        file.seek(position)


CONTROL_TASKS = {"test:pause", "test:resume", "test:status", "test:cancel"}
INFO_FLAGS = {"--help", "-h", "--list", "-l", "--list-all", "-a", "--version", "--summary", "--status", "--dry", "-n", "--completion", "--experiments"}
VALUE_FLAGS = {"-d", "--dir", "-t", "--taskfile", "-o", "--output", "--sort", "-I", "--interval", "-C", "--concurrency", "--output-group-begin", "--output-group-end", "--completion"}
TASK_BOOL_FLAGS = (INFO_FLAGS - {"--completion"}) | {
    "-c", "--color", "--disable-fuzzy", "-x", "--exit-code", "-F", "--failfast", "-f", "--force",
    "-g", "--global", "-i", "--init", "--insecure", "--interactive", "-j", "--json", "--nested",
    "--no-status", "--output-group-error-only", "-p", "--parallel", "-s", "--silent", "-v", "--verbose",
    "-w", "--watch", "-y", "--yes"}
TASK_INFO_ALIASES = {"-h": "--help", "-l": "--list", "-a": "--list-all", "-n": "--dry"}


def task_arguments(arguments):
    """Parse Task options once, keeping flag values out of control decisions."""
    names, variables, options, normalized = [], {}, {}, []
    index = 0
    while index < len(arguments):
        arg = arguments[index]
        if arg == "--":
            normalized.extend(arguments[index:])
            break
        if not arg.startswith("-"):
            normalized.append(arg)
            if "=" in arg:
                key, value = arg.split("=", 1)
                variables[key] = value
            else:
                names.append(arg)
            index += 1
            continue
        name, separator, value = arg.partition("=")
        if not arg.startswith("--") and len(name) > 2:
            short = name[:2]
            if short in VALUE_FLAGS:
                name, separator, value = short, "=", arg[2:]
            elif all("-" + letter in TASK_BOOL_FLAGS for letter in name[1:]) and not separator:
                for letter in name[1:]:
                    flag = "-" + letter
                    options[TASK_INFO_ALIASES.get(flag, flag)] = True
                    normalized.append(flag)
                index += 1
                continue
        if name in VALUE_FLAGS:
            if not separator:
                index += 1
                if index == len(arguments):
                    raise ValueError(f"Task option {name} requires a value")
                value = arguments[index]
            if name in {"-C", "--concurrency"}:
                try:
                    int(value)
                except ValueError:
                    raise ValueError(f"Task option {name} requires an integer") from None
            options[name] = value
            normalized.extend([name, value])
        elif name in TASK_BOOL_FLAGS:
            if separator and value not in {"true", "false", "1", "0", "t", "f", "TRUE", "FALSE", "True", "False", "T", "F"}:
                raise ValueError(f"Task option {name} requires a boolean")
            enabled = not separator or value in {"true", "1", "t", "TRUE", "True", "T"}
            options[TASK_INFO_ALIASES.get(name, name)] = enabled
            normalized.append(arg)
        else:
            raise ValueError(f"unsupported Task option {arg!r}; use ./task --help for supported options")
        index += 1
    return {"names": names, "variables": variables, "options": options, "arguments": normalized}


def task_names(arguments):
    return task_arguments(arguments)["names"]


def scheduled_task(arguments):
    parsed = task_arguments(arguments)
    if any(parsed["options"].get(flag) for flag in INFO_FLAGS):
        return False
    names = parsed["names"]
    from verification_plan import catalog, declared_names
    data = catalog()
    scheduling = data["scheduling"]
    interactive = [name for name in names if name in scheduling["interactive"]]
    if interactive:
        if len(names) != 1:
            raise ValueError(f"run the interactive {interactive[0]} separately from other targets")
        cli = arguments[arguments.index("--") + 1:] if "--" in arguments else []
        if cli == scheduling["interactive"][interactive[0]]:
            return True
    if any(name in CONTROL_TASKS for name in names):
        if len(names) != 1:
            raise ValueError("run test pause, resume, and status controls separately")
        return False

    def admitted(name):
        """A variable value outside a target's declared set runs it outside the queue."""
        return all(parsed["variables"].get(variable, os.environ.get(variable, "")) in values
                   for variable, values in scheduling["variables"].get(name, {}).items())

    declared = declared_names(data)
    return not names or any(
        name in declared or any(fnmatch.fnmatchcase(name, pattern) for pattern in scheduling["scheduled"])
        for name in names if admitted(name)
    )


def validate_task_selection(arguments):
    from verification_plan import validate_selection
    separator = arguments.index("--") if "--" in arguments else len(arguments)
    validate_selection(task_names(arguments), arguments[separator + 1:])


def validate_worktree_inputs(root, arguments):
    from verification_lifecycle.worktree_inputs import verify_worktree_inputs
    separator = arguments.index("--") if "--" in arguments else len(arguments)
    verify_worktree_inputs(root, task_names(arguments), arguments[separator + 1:])


def refuse_below_shell_floor(arguments):
    from verification_plan import shell_floor_refusal
    refusal = shell_floor_refusal(task_names(arguments))
    if refusal:
        raise ValueError(refusal)


ARGUMENT_PROBE = "PW_TASK_ARGUMENT_PROBE"


def probe_task_request(binary, root, arguments):
    """Task resolves names and CLI_ARGS only when it runs, so a request it would reject or narrow
    to nothing is dry-run here, before it waits for admission."""
    parsed = task_arguments(arguments)
    cli = arguments[arguments.index("--") + 1:] if "--" in arguments else []
    resolution = [*(f"{key}={value}" for key, value in parsed["variables"].items()),
                  *(item for name in ("-t", "--taskfile", "-d", "--dir") if name in parsed["options"]
                    for item in (name, parsed["options"][name]))]
    # Each target is probed alone so one that forwards arguments cannot hide one that drops them.
    for names in ([[name] for name in parsed["names"]] if cli and parsed["names"] else [parsed["names"]]):
        probe = subprocess.run([binary, "-d", root, *resolution, "--dry", "--force", *names,
                                *(["--", ARGUMENT_PROBE] if cli else [])],
                               stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=120)
        output = re.sub(r"\x1b\[[0-9;]*m", "", probe.stdout + probe.stderr)
        if probe.returncode:
            reasons = [line.removeprefix("task: ") for line in output.splitlines()
                       if line.startswith("task: ") and not line.startswith(("task: [", "task: Available"))]
            raise ValueError(f"{(reasons or output.strip().splitlines() or [f'Task exited {probe.returncode}'])[-1]}"
                             ". No verification was queued")
        if cli and ARGUMENT_PROBE not in output:
            raise ValueError(f"{names[0] if names else 'default'} passes nothing after -- to its commands; Task "
                             f"would drop {shlex.join(cli)} and run the whole target. No verification was queued")


def serial_task_arguments(arguments):
    result = []
    arguments = task_arguments(arguments)["arguments"]
    index = 0
    while index < len(arguments):
        arg = arguments[index]
        if arg == "--":
            result.extend(arguments[index:])
            break
        if arg in VALUE_FLAGS:
            if arg not in {"-C", "--concurrency"}:
                result.extend(arguments[index:index + 2])
            index += 2
        else:
            result.append(arg)
            index += 1
    return ["--concurrency", "1", *result]


def process_parents():
    if os.name == "nt":
        output = subprocess.check_output(["powershell", "-NoProfile", "-Command",
            "Get-CimInstance Win32_Process | Select-Object ProcessId,ParentProcessId | ConvertTo-Json -Compress"], text=True)
        return {entry["ProcessId"]: entry["ParentProcessId"] for entry in json.loads(output)}
    output = subprocess.check_output(["ps", "-axo", "pid=,ppid="], text=True)
    return {int(pid): int(parent) for pid, parent in (line.split() for line in output.splitlines())}


def is_descendant(pid, ancestor, parents):
    seen = set()
    while pid in parents and pid not in seen:
        if pid == ancestor:
            return True
        seen.add(pid)
        pid = parents[pid]
    return False


class Queue:
    lock_file = staticmethod(lock_file)

    def __init__(self, root, history):
        """`root` holds admission state; `history` holds the durations of passing whole-target runs."""
        self.root = Path(root)
        self.history = Path(history)
        self.history.mkdir(mode=0o700, parents=True, exist_ok=True)
        self.root.mkdir(mode=0o700, parents=True, exist_ok=True)
        if os.name != "nt" and self.root.stat().st_uid != os.getuid():
            raise ValueError("test execution directory belongs to another user")
        self.root.chmod(0o700)

    @contextlib.contextmanager
    def locked(self):
        with (self.root / "queue.lock").open("a+") as lock:
            lock_file(lock)
            yield

    def entries(self):
        entries = []
        for path in self.root.glob("*.lease"):
            stale = False
            with path.open("r+") as lease:
                try:
                    lock_file(lease, blocking=False)
                except BlockingIOError:
                    entries.append(json.load(lease))
                else:
                    from verification_batch import recover_abandoned
                    try:
                        entry = json.load(lease)
                    except json.JSONDecodeError:
                        entry = {}
                    if retained(entry):
                        entries.append(entry)
                    else:
                        stale = True
                        recover_abandoned(entry)
            if stale:
                path.unlink()
                path.with_suffix(".batch.json").unlink(missing_ok=True)
                path.with_suffix(".progress").unlink(missing_ok=True)
        return sorted(entries, key=lambda entry: entry["ticket"])

    def pause(self, reason):
        with self.locked():
            (self.root / "paused.json").write_text(json.dumps({"reason": reason, "at": time.time()}))

    def resume(self):
        with self.locked():
            (self.root / "paused.json").unlink(missing_ok=True)

    def status(self):
        with self.locked():
            pause = self.root / "paused.json"
            from verification_resources import capacity, entries
            operations = entries(self, lock_file)
            reserved = sum(entry["workers"] for entry in operations if entry["state"] == "running")
            return {"paused": json.loads(pause.read_text()) if pause.exists() else None, "runs": self.entries(),
                    "capacity": {"workers": capacity(), "reserved": reserved, "available": max(0, capacity() - reserved)},
                    "operations": operations}

    def inherited(self):
        return self.inherited_entry() is not None

    def inherited_entry(self):
        ticket = os.environ.get("PW_TEST_EXECUTION_TICKET", "")
        if not ticket:
            return None
        with self.locked():
            entry = next((entry for entry in self.entries() if entry["ticket"] == ticket), None)
        if not entry or entry["state"] != "running":
            return None
        from verification_batch import inherited_lease
        if inherited_lease(self, entry, lock_file):
            return entry
        parents = process_parents()
        if any(is_descendant(os.getpid(), pid, parents)
               for pid in (entry["pid"], entry.get("child_pid", 0),
                           *entry.get("operation_pids", {}).values())):
            return entry
        return None

    def inherited_admission(self, entry):
        resource_fd = os.environ.get("PW_TEST_RESOURCE_FD", "")
        if resource_fd:
            with self.locked():
                try:
                    fd = int(resource_fd)
                    fd_stat = os.fstat(fd)
                    raw = os.pread(fd, 1 << 20, 0)
                    op = json.loads(raw.decode("utf-8").strip())
                except (OSError, ValueError, json.JSONDecodeError) as error:
                    raise ValueError(f"cannot read parent resource custody: {error}") from error
                if (not isinstance(op, dict) or op.get("state") != "running"
                        or op.get("batch") != entry["ticket"]):
                    raise ValueError("invalid or mismatched parent resource custody")
                ticket = op.get("ticket")
                resource_path = self.root / f"{ticket}.resource" if isinstance(ticket, str) else None
                try:
                    live_stat = resource_path.stat() if resource_path is not None else None
                except OSError:
                    live_stat = None
                if live_stat is None or (live_stat.st_dev, live_stat.st_ino) != (fd_stat.st_dev, fd_stat.st_ino):
                    raise ValueError("parent resource descriptor does not match a live reservation")
            return inherited_resources(op)
        from verification_resources import entries as reservations
        with self.locked():
            ops = [op for op in reservations(self, lock_file)
                   if op.get("batch") == entry["ticket"] and op.get("state") == "running"]
        if len(ops) > 1:
            raise ValueError("ambiguous parent custody: multiple running reservations without PW_TEST_RESOURCE_FD")
        return inherited_resources(ops[0] if ops else entry.get("admission"))


class Lease:
    def __init__(self, queue, name, workers, metadata=None):
        from verification_lifecycle.thinmint import scheduler_revision
        self.queue = queue
        self.entry = {"pid": os.getpid(), "owner_identity": owner_identity(os.getpid()),
                      "name": name, "source": os.getcwd(), "workers": workers,
                      "scheduler_revision": scheduler_revision(),
                      "state": "queued", "queued_at": time.time()}
        if os.name != "nt":
            self.entry["run_root"] = str(run_root(os.environ))
        self.entry.update(metadata or {})
        self.path = None
        self.file = None

    def __enter__(self):
        with self.queue.locked():
            entries = self.queue.entries()
            sequence = max((int(entry["ticket"].split("-", 1)[0]) for entry in entries), default=0) + 1
            self.entry["ticket"] = f"{sequence:020d}-{uuid.uuid4().hex}"
            self.path = self.queue.root / (self.entry["ticket"] + ".lease")
            self.file = self.path.open("x+")
            lock_file(self.file)
            self.write()
        return self

    def write(self):
        body = json.dumps(self.entry)
        # Padding overwrites longer metadata without truncating the lease.
        body = body.ljust(max(len(body), os.fstat(self.file.fileno()).st_size))
        self.file.seek(0)
        self.file.write(body)
        self.file.flush()

    def acquire(self, reservation):
        """An invocation is admitted when its reservation is: declared resources, FIFO per conflict."""
        last_notice = 0.0
        last_state = None
        while True:
            base_ctx = memory_context()
            with self.queue.locked():
                paused = (self.queue.root / "paused.json").exists()
                from verification_resources import dedicated_host, entries as reservations
                records = reservations(self.queue, lock_file)
                io_state = record_io_sample(self.queue, dedicated=dedicated_host())
                decision = decide_operation(
                    reservation.entry, records,
                    paused=paused, memory_history=read_memory_peaks(self.queue),
                    mem_ctx=memory_context_with_rss(base_ctx, records),
                    io_state=io_state, warm_builds=read_warm_builds(self.queue),
                )
                blocker = decision["first_blocker"]
                if decision["admission_state"] == "unschedulable":
                    reservation.entry["blocked_on"] = blocker["reason"]
                    reservation.entry["unschedulable"] = blocker
                    reservation.write()
                    raise UnschedulableError(blocker)
                if decision["admission_state"] == "admissible":
                    started = time.time()
                    workers = decision["planned_grant"]
                    update = {"workers": workers, "admitted_workers": workers,
                              "state": "running", "started_at": started, "blocked_on": None}
                    if workers != reservation.entry["workers"]:
                        update["estimate"] = None
                    if decision.get("planned_memory_mib") is not None:
                        update["memory_mib"] = decision["planned_memory_mib"]
                        update["admitted_memory_mib"] = decision["planned_memory_mib"]
                    if decision.get("memory_source") is not None:
                        update["memory_source"] = decision["memory_source"]
                        update["admitted_memory_source"] = decision["memory_source"]
                    if isinstance(decision.get("cold_build"), bool):
                        update["cold_build"] = decision["cold_build"]
                    reservation.entry.update(update)
                    reservation.write()
                    self.entry.update(workers=workers, state="running", started_at=started)
                    self.write()
                    return
                reason = blocker["reason"] if blocker is not None else "waiting"
                reservation.entry["blocked_on"] = reason
                reservation.write()
            if reason != last_state:
                print(f"test execution: {self.entry['name']} queued ({reason})", file=sys.stderr, flush=True)
                if last_state is None:
                    print("test execution: wait on this command session for the result; no status polling is needed",
                          file=sys.stderr, flush=True)
                last_state = reason
            if time.monotonic() - last_notice >= SAMPLE_SECONDS:
                report(self.queue, self.entry["ticket"])
                last_notice = time.monotonic()
            time.sleep(0.25)

    def __exit__(self, *_):
        with self.queue.locked():
            self.file.close()
            # Descendants may still hold an inherited descriptor after the owner exits.
            self.queue.entries()


def bounded_go_arguments(arguments, environment):
    env = bounded_environment(environment, worker_budget(environment))
    limits = {"-p": int(env["GO_TEST_P"]), "-parallel": int(env["GO_TEST_PARALLEL"]),
              "-test.parallel": int(env["GO_TEST_PARALLEL"])}
    result = []
    index = 0
    while index < len(arguments):
        arg = arguments[index]
        if arg in {"-args", "--args"}:
            result.extend(arguments[index:])
            break
        name, separator, value = arg.partition("=")
        if name in {"-run", "-bench", "-skip", "-test.run", "-test.bench", "-test.skip"} and not separator:
            result.extend(arguments[index:index + 2])
            index += 2
            continue
        if name in limits:
            if not separator:
                index += 1
                if index == len(arguments):
                    raise ValueError(f"{name} requires a value")
                value = arguments[index]
            count = int(value)
            if count < 1:
                raise ValueError(f"{name} must be positive")
            result.append(f"{name}={min(count, limits[name])}")
        else:
            result.append(arg)
        index += 1
    return env, result


def _assert_within_parent(name, spec, parent_admission):
    parent_locks = set(parent_admission.get("locks", ()))
    if "*" in parent_locks:
        return
    parent_shared = set(parent_admission.get("shared_locks", ()))
    requested_locks = set(spec.get("locks", ()))
    requested_shared = set(spec.get("shared_locks", ()))
    if "*" in requested_locks:
        raise ValueError(
            f"cannot escalate {name!r} to exclusive host-wide admission under shared parent custody"
        )
    missing = sorted(requested_locks - parent_locks)
    if missing:
        raise ValueError(
            f"cannot escalate {name!r} to acquire lock(s) {', '.join(missing)} not held by parent custody"
        )
    exclusive_upgrade = sorted((requested_locks - requested_shared) & parent_shared)
    if exclusive_upgrade:
        raise ValueError(
            f"cannot escalate {name!r} to exclusive lock(s) {', '.join(exclusive_upgrade)} held shared by parent custody"
        )


def run(queue, name, command, spec=EXCLUSIVE, record=False, *, label=None, thinmint_plan=None, repo_root=None):
    """Run outside a shared batch, holding `spec` for the whole command; nested requests inherit it.
    `record` keeps the duration of a passing run under `name`."""
    from verification_lifecycle.thinmint import admission_ceiling, lock_source, prepare_execution, scheduler_revision
    parent = queue.inherited_entry()
    if parent is not None:
        if thinmint_plan is not None:
            parent_admission = queue.inherited_admission(parent)
            _assert_within_parent(name, spec, parent_admission)
            ceiling = min(int(parent_admission["workers"]), worker_budget(os.environ))
            grant = demand(spec, admission_ceiling(thinmint_plan, ceiling))
            child_env, prepared_command = prepare_execution(thinmint_plan, command, os.environ, grant)
            env = foreground_git_environment(child_env)
            os.execvpe(prepared_command[0], prepared_command, env)
        if name.startswith("thinmint-"):
            parent_admission = queue.inherited_admission(parent)
            _assert_within_parent(name, spec, parent_admission)
        os.execvpe(command[0], command, os.environ)
    ceiling = worker_budget(os.environ)
    if thinmint_plan is not None:
        ceiling = admission_ceiling(thinmint_plan, ceiling)
    planned_workers = demand(spec, ceiling)
    permanent = check_schedulable({**spec, "name": name, "workers": planned_workers})
    if permanent is not None:
        print(f"test execution: {name}: Unschedulable on this host: {permanent['reason']}",
              file=sys.stderr, flush=True)
        return 2
    metadata = {"kind": "invocation", "scheduler_revision": scheduler_revision()}
    if label is not None:
        metadata["label"] = label
    source = lock_source(name, spec)
    if source is not None:
        metadata["lock_source"] = source
    with Lease(queue, name, ceiling, metadata) as lease, \
            Reservation(queue, lock_file, lease.entry["ticket"], name, spec, ceiling,
                        order_of(lease.entry), metadata=metadata,
                        repo_root=repo_root or Path.cwd(), environment=os.environ) as reservation, \
            (operation_temp("run") if os.name != "nt" else contextlib.nullcontext((None, None))) as (temp, temp_lease):
        workers = reservation.entry["workers"]
        with queue.locked():
            lease.entry.update(workers=workers, reservation=reservation.entry["ticket"],
                               admission=admission_identity(reservation.entry))
            lease.write()
        print(admission_notice(queue, queue.status(), name, reservation.entry), file=sys.stderr, flush=True)
        try:
            lease.acquire(reservation)
        except UnschedulableError as error:
            print(f"test execution: {name}: Unschedulable on this host: {error}", file=sys.stderr, flush=True)
            return 2
        workers = reservation.entry["workers"]
        if thinmint_plan is not None:
            child_env, command = prepare_execution(thinmint_plan, command, os.environ, workers)
            env = foreground_git_environment(child_env)
        else:
            env = foreground_git_environment(bounded_environment(os.environ, workers))
        env.pop("PW_TEST_STAGE_PROGRESS", None)
        progress = lease.path.with_suffix(".progress") if spec.get("progress") else None
        if progress is not None:
            progress.unlink(missing_ok=True)
            env["PW_TEST_STAGE_PROGRESS"] = str(progress)
        from verification_cache import Maintenance
        maintenance = Maintenance(queue, env)
        # Shared batches maintain the cache beside their stages; an exclusive command has no batch to do it.
        if "*" in reservation.entry["locks"]:
            maintenance.run()
        env.update(PW_TEST_EXECUTION_ROOT=str(queue.root), PW_TEST_EXECUTION_TICKET=lease.entry["ticket"])
        # The child retains admission and its reservation if its supervisor is interrupted.
        fd = fcntl.fcntl(lease.file.fileno(), fcntl.F_DUPFD, 200) if os.name != "nt" else None
        if fd is not None:
            env = temp_environment(env, temp)
            env.update(PW_TEST_EXECUTION_FD=str(fd), PW_TEST_RESOURCE_FD=str(reservation.file.fileno()))
            with queue.locked():
                lease.entry["lease_fd"] = fd
                lease.write()
        process_options = ({"pass_fds": (fd, reservation.file.fileno(), temp_lease), "start_new_session": True}
                           if fd is not None else {})
        child = None
        cleanup_blocked = False
        terminal = False
        try:
            print(f"test execution: {name} admitted (worker budget {workers})", file=sys.stderr, flush=True)
            started = time.time()
            child = subprocess.Popen(command, env=env, **process_options)
            with queue.locked():
                lease.entry["child_pid"] = child.pid
                lease.entry["child_identity"] = identity(child.pid)
                if progress is not None:
                    lease.entry["activity_paths"] = [str(progress)]
                lease.write()
                reservation.entry.update(child_pid=child.pid, child_identity=lease.entry["child_identity"])
                if progress is not None:
                    reservation.entry["activity_paths"] = [str(progress)]
                reservation.write()
            peak_rss = None
            last_report = time.monotonic()
            while True:
                sample = process_tree_rss_mib(child.pid)
                if sample is not None:
                    peak_rss = sample if peak_rss is None else max(peak_rss, sample)
                    reservation.record_rss(sample)
                try:
                    code = child.wait(timeout=RSS_SAMPLE_INTERVAL_SECONDS)
                    terminal = True
                except subprocess.TimeoutExpired:
                    if time.monotonic() - last_report >= SAMPLE_SECONDS:
                        report(queue, lease.entry["ticket"])
                        last_report = time.monotonic()
                    continue
                if code == 0:
                    record_warm_builds(queue, reservation.entry)
                if code == 0 and record and ran_at_full_width(reservation.entry):
                    record_duration(queue, [name], time.time() - started)
                    if peak_rss is not None:
                        record_memory_peak(queue, name, sys.platform, workers, peak_rss)
                break
        finally:
            if child is not None and child.poll() is None:
                if os.name == "nt":
                    subprocess.run(["taskkill", "/PID", str(child.pid), "/T", "/F"],
                                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
                else:
                    os.killpg(child.pid, signal.SIGTERM)
                try:
                    child.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    if os.name == "nt":
                        child.kill()
                    else:
                        os.killpg(child.pid, signal.SIGKILL)
                    child.wait()
            # An interrupted owner cannot turn its own cleanup kill into terminal authority.
            if terminal:
                cleanup_blocked = TerminalSettlement(queue, reservation, child).finish()
            if fd is not None:
                os.close(fd)
            if terminal:
                cleanup_blocked |= TerminalSettlement(queue, lease, child).finish()
            if progress is not None:
                progress.unlink(missing_ok=True)
        return 2 if cleanup_blocked else code


def main():
    from verification_batch import inherited_custody
    # Read before this process opens files of its own.
    custody = inherited_custody(os.environ)
    # Native command fixtures need the interpreter behind the launcher, before test PATH isolation.
    os.environ["PW_TEST_HOST_PYTHON"] = str(Path(sys.executable).resolve())
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["task", "run", "holding", "pause", "resume", "status", "cancel",
                                          "go-arguments", "backstop", "plan", "batch-supervise", "batch-execute",
                                          "job-supervise"])
    parser.add_argument("--name", default="verification")
    parser.add_argument("--label", default=None)
    parser.add_argument("--reason", default="Paused by request")
    arguments = sys.argv[1:]
    separator = arguments.index("--") if "--" in arguments else len(arguments)
    args = parser.parse_args(arguments[:separator])
    command = arguments[separator + 1:]
    if args.label is not None:
        if args.action != "run":
            raise ValueError("--label is only supported for run")
        from verification_lifecycle.thinmint import validate_label
        validate_label(args.label)
    if args.action == "go-arguments":
        env, bounded = bounded_go_arguments(command, os.environ)
        values = [*(env[name] for name in GO_CONCURRENCY_ENV_VARS), str(int(go_flags(env, bounded).race))]
        sys.stdout.buffer.write(("\0".join([*values, *bounded]) + "\0").encode())
        return 0
    if args.action == "backstop":
        from verification_plan import backstop_seconds
        print(backstop_seconds(args.name))
        return 0
    task_request = None
    default_root = Path(tempfile.gettempdir()) / "test-execution" if os.name == "nt" else Path(f"/tmp/test-execution-{os.getuid()}")
    queue = Queue(os.environ.get("PW_TEST_EXECUTION_ROOT", default_root), user_cache_base() / "verification")
    if args.action == "task":
        binary, root, *arguments = command
        if arguments and arguments[0] in {"--background", "--wait"}:
            from verification_jobs import completion_command, submit, wait
            if arguments[0] == "--background":
                callback, background_arguments = completion_command(arguments[1:])
                refuse_below_shell_floor(background_arguments)
            if queue.inherited():
                raise ValueError("verification job controls cannot run inside an admitted check")
            if arguments[0] == "--wait":
                if len(arguments) != 2:
                    raise ValueError("usage: ./task --wait <job-id>")
                return wait(root, arguments[1], lock_file)
            if not scheduled_task(background_arguments):
                raise ValueError("--background requires a queued verification command")
            validate_task_selection(background_arguments)
            validate_worktree_inputs(root, background_arguments)
            probe_task_request(binary, root, background_arguments)
            return submit(root, binary, background_arguments, str(Path(__file__).resolve()), callback)
        refuse_below_shell_floor(arguments)
        if not scheduled_task(arguments):
            parsed = task_arguments(arguments)
            if (not any(parsed["options"].get(flag) for flag in INFO_FLAGS)
                    and parsed["names"] == ["test:status"] and "--" in arguments):
                from verification_lifecycle.comparison import run_status
                return run_status(queue, root, arguments[arguments.index("--") + 1:], binary=binary)
            os.execv(binary, [binary, "-d", root, *arguments])
        validate_task_selection(arguments)
        validate_worktree_inputs(root, arguments)
        # A nested request inside an admitted check runs at once, so there is no wait to protect.
        if not queue.inherited():
            probe_task_request(binary, root, arguments)
        # Task's `sources:` checksum ignores arguments and unlisted inputs, so a requested target always runs.
        command = [binary, "-d", root, "--force", *serial_task_arguments(arguments)]
        args.name = ", ".join(task_names(arguments)) or "check-fast"
        task_request = (root, binary, arguments)
    if args.action == "job-supervise":
        from verification_jobs import supervise
        directory, binary, root, *arguments = command
        return supervise(directory, binary, root, arguments, str(Path(__file__).resolve()), lock_file,
                         task_names(arguments))
    if args.action == "holding":
        return 0 if queue.inherited() else 1
    if args.action == "pause":
        queue.pause(args.reason)
        print("Test execution paused. Active work may finish; queued work will wait.")
        return 0
    if args.action == "resume":
        queue.resume()
        print("Test execution resumed.")
        return 0
    if args.action == "status":
        from verification_lifecycle.comparison import run_status
        return run_status(queue, Path.cwd(), command)
    if args.action == "cancel":
        from verification_cancel import cancel
        if queue.inherited():
            raise ValueError("cancellation cannot run inside an admitted check")
        return cancel(queue, command)
    if args.action == "batch-supervise":
        from verification_batch import supervise
        if os.name == "nt":
            raise ValueError("shared batches require POSIX lease inheritance")
        return supervise(queue, command[0], int(command[1]))
    if args.action == "batch-execute":
        from verification_execute import Executor
        if not queue.inherited():
            raise ValueError("batch execution requires active admission")
        return Executor(queue, command[0], custody).run()
    if args.action == "plan":
        separator = command.index("--") if "--" in command else len(command)
        if not queue.inherited():
            from verification_plan import invocation_profile
            return run(queue, "verification plan", [sys.executable, __file__, "plan", "--", *command],
                       invocation_profile(command[:separator], command[separator + 1:]))
        from verification_execute import direct
        return direct(command[:separator], command[separator + 1:], custody)
    from verification_plan import catalog
    # A script that admits itself by name holds what the catalog declares for that name.
    spec = catalog()["resources"].get(args.name, EXCLUSIVE) if args.action == "run" else EXCLUSIVE
    if task_request and not queue.inherited():
        from verification_plan import execution_environment, invocation_profile, request
        from verification_batch import subscribe
        env = execution_environment({**os.environ, "PW_TEST_WORKERS": str(worker_budget(os.environ))})
        plan = request(task_request[2], env)
        if plan is not None and os.name != "nt":
            plan["keep_going"] = os.environ.get("PW_TEST_KEEP_GOING") == "1"
            return subscribe(queue, Lease, lock_file, *task_request, plan, env)
        arguments = task_request[2]
        cli = arguments[arguments.index("--") + 1:] if "--" in arguments else []
        spec = invocation_profile(task_names(arguments), cli)
    if not command:
        parser.error("a command is required after --")
    if task_request:
        # A selection measures part of a target, so only a whole-target run joins its history.
        return reported_run(queue, args.name, command, spec, record="--" not in task_request[2],
                            repo_root=task_request[0])
    thinmint_plan = None
    if args.action == "run" and args.name == "thinmint":
        from verification_lifecycle.thinmint import validate_command
        thinmint_plan = validate_command(command, os.environ, inherited=queue.inherited())
    return run(queue, args.name, command, spec, label=args.label, thinmint_plan=thinmint_plan)


def reported_run(queue, name, command, spec, record, *, repo_root=None):
    """A requested target outside a shared batch ends with the same block; a nested one execs away in run."""
    from verification_lifecycle.digest import deliver, invocation_digest
    from verification_plan import EXIT_UNVERIFIED, outcome_exit
    try:
        code = run(queue, name, command, spec, record, repo_root=repo_root)
    except KeyboardInterrupt:
        deliver(invocation_digest(name, 130, status="unverified", reason="Interrupted before a result"))
        raise
    if code:
        # run returns 2 when it could not settle the command's cleanup or the target cannot run on this host.
        unverified = code == EXIT_UNVERIFIED or outcome_exit(code) == EXIT_UNVERIFIED
        deliver(invocation_digest(name, code, status="unverified" if unverified else "failed"))
    return code


def interrupted(signum, _frame):
    raise KeyboardInterrupt(signum)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, interrupted)
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        sys.exit(130)
    except (ValueError, OSError) as error:
        print(f"test execution: {error}", file=sys.stderr)
        sys.exit(2)
