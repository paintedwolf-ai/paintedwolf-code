#!/usr/bin/env python3
"""`go test -exec` program for shared verification stages.

Gives each test binary what is left of the run's time limit as its Go timeout. In a shared stage it also
reports each package's outcome the moment its test binary exits, holds it to its memory budget, and fails
it for processes it leaves behind.
"""

import json
import math
import os
from pathlib import Path
import re
import select
import signal
import socket
import sys
import tempfile
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
from verification_health import QUIET_SECONDS, SAMPLE_SECONDS  # noqa: E402
from verification_lifecycle import backstop, custody, go_scratch, wait_advisory  # noqa: E402
from ci_policy.resources import Monitor, budget, runtime_environment  # noqa: E402

CONTROL_ENV = (go_scratch.POLICY, "PW_TEST_STAGE_EVENTS", "PW_TEST_RACE", "PW_TEST_SCRATCH_ROOT", "PW_TEST_MODULE_ROOT",
               "PW_TEST_STAGE_ID", "PW_TEST_BATCH_DIRECTORY", "PW_TEST_PACKAGE_WORKERS", "PW_TEST_PACKAGE_STARTS",
               "PW_TEST_STAGE_STARTED_MONOTONIC",
               "PW_TEST_STAGE_CONTINUATION", "PW_TEST_STAGE_CONTINUE_STATE",
               "PW_TEST_NESTED_STAGE_EVENTS", "PW_TEST_NESTED_STAGE_RAW", "PW_TEST_NESTED_PACKAGE_STARTS",
               "PW_TEST_NESTED_PACKAGES")
# Every process a package starts inherits this entry unless it clears its environment.
OWNER_ENV = "PW_TEST_PACKAGE_OWNER"
# A test the watchdog found waiting is as much the failure as one that reported it.
FAILED_TEST = re.compile(r"^\s*--- FAIL: (\S+)|^pending wait: (\S+): ")
MAX_FAILED_TESTS = 20
MAX_OUTPUT_BYTES = 64 << 20


def write_all(data):
    view = memoryview(data)
    while view:
        view = view[os.write(1, view):]


def bounded(arguments, environ, now):
    """The binary's arguments with its Go timeout set to what is left of the run, and when to ask it
    for its pending waits so they print before Go's timeout stacks; None when the watchdog alone bounds it."""
    timeout = backstop.binary_timeout(environ, now)
    if timeout is None:
        return arguments, None
    kept = [argument for argument in arguments if argument.partition("=")[0] != "-test.timeout"]
    return [f"-test.timeout={timeout:.3f}s", *kept], now + timeout - backstop.REPORT_SECONDS


def execute(binary, arguments, env, owner, observe_forks, settle, resource_limit=None, report_at=None, *,
            cpu=None, on_advisory=None):
    """Run the binary with combined output streamed through.

    Returns (wait status, output, forked, resource violation, leaked processes, memory observation).
    Once the binary exits, settle removes what it left behind, so a leaked holder of the output
    cannot delay the outcome.
    """
    output_read, output_write = os.pipe()
    launch, child_launch = socket.socketpair()
    pid = os.fork()
    if pid == 0:
        try:
            os.close(output_read)
            launch.close()
            # Fork events are watched from before the binary's first instruction.
            child_launch.recv(1)
            os.dup2(output_write, 1)
            os.dup2(output_write, 2)
            # An inherited file identifies descendants even after they leave the group.
            os.set_inheritable(owner.fileno(), True)
            os.execve(binary, [binary, *arguments], env)
        finally:
            os._exit(127)
    os.close(output_write)
    child_launch.close()
    watch = None
    if observe_forks:
        watch = select.kqueue()
        watch.control([select.kevent(pid, filter=select.KQ_FILTER_PROC,
                                     flags=select.KQ_EV_ADD | select.KQ_EV_CLEAR,
                                     fflags=select.KQ_NOTE_FORK)], 0, 0)
    running = True
    monitor = None

    def forward(number, _frame):
        if running:
            os.kill(pid, number)

    for signum in (signal.SIGTERM, signal.SIGINT, signal.SIGQUIT, signal.SIGHUP, signal.SIGUSR1):
        signal.signal(signum, forward)
    launch.sendall(b"x")
    captured, forked, status, open_output = bytearray(), False, None, True
    scanner = wait_advisory.StreamScanner() if on_advisory is not None else None

    def drain_forks():
        nonlocal forked
        if watch is not None:
            for event in watch.control(None, 16, 0):
                forked = forked or bool(event.fflags & select.KQ_NOTE_FORK)

    def read_output():
        nonlocal open_output
        chunk = os.read(output_read, 1 << 16)
        if not chunk:
            open_output = False
            return
        write_all(chunk)
        if len(captured) <= MAX_OUTPUT_BYTES:
            captured.extend(chunk)
        if scanner is not None:
            for record in scanner.feed(chunk):
                on_advisory(record)

    while status is None:
        sources = [output_read] if open_output else []
        if launch.fileno() >= 0:
            sources.append(launch)
        if watch is not None:
            sources.append(watch.fileno())
        try:
            readable, _, _ = select.select(sources, [], [], 0.2)
        except InterruptedError:
            readable = []
        if launch in readable:
            # The non-inheritable child endpoint closes when exec replaces the wrapper image.
            launch.close()
            if resource_limit and Path("/proc").is_dir():
                monitor = Monitor(pid, resource_limit)
        if watch is not None and watch.fileno() in readable:
            drain_forks()
        if open_output and output_read in readable:
            read_output()
            if not open_output and monitor:
                monitor.observe()
        if report_at is not None and time.monotonic() >= report_at:
            os.kill(pid, signal.SIGUSR1)
            report_at = None
        for over in monitor.sample() if monitor else ():
            if over == pid:
                # The PID was forked above and has not been reaped, so it cannot have been reused.
                os.kill(pid, signal.SIGKILL)
            else:
                # The test that waits for this process fails and names itself.
                held = os.fstat(owner.fileno())
                custody.signal_holder(over, custody.birth(over), owner.name, (held.st_dev, held.st_ino), signal.SIGKILL)
        finished, code, usage = os.wait4(pid, os.WNOHANG)
        if finished:
            status, running = code, False
            # Charge this binary and its reaped children, excluding the wrapper's cleanup.
            if cpu is not None:
                cpu.update(user_seconds=usage.ru_utime, system_seconds=usage.ru_stime)
    drain_forks()
    observed = forked if watch is not None else None
    leaked = settle() if observed is not False else {}
    # What the binary wrote is already in the pipe; anything still holding it open is not waited for.
    while open_output and select.select([output_read], [], [], 0)[0]:
        read_output()
    if scanner is not None:
        for record in scanner.finish():
            on_advisory(record)
    os.close(output_read)
    launch.close()
    memory = monitor.finalize() if monitor else None
    return status, bytes(captured), observed, monitor.violation if monitor else None, leaked, memory


# A supervised child settles itself once the engine exits: its lifetime pipe closes, it kills its
# tree, and it exits. The scan lets that bounded settlement finish so a package is not failed for
# children that were already on their way out; survivors at the deadline are leaks.
SETTLE_WINDOW = 5.0
SETTLE_POLL = 0.1


def settle_package_children(owner, entry):
    """Settle and name every live process that kept the package's file or environment entry."""
    stat = os.fstat(owner.fileno())
    expected = (stat.st_dev, stat.st_ino)
    deadline = time.monotonic() + SETTLE_WINDOW
    while True:
        found = (custody.lease_holders(owner.name) | custody.carriers(entry)) - {os.getpid()}
        if not found:
            return {}
        births = {pid: custody.birth(pid) for pid in found}
        names = custody.commands(found)
        stable = {pid: names[pid] for pid, created in births.items()
                  # A process gone by the time it is named exited on its own.
                  if created is not None and pid in names and custody.birth(pid) == created}
        if not stable:
            return {}
        if time.monotonic() >= deadline:
            for pid, created in births.items():
                if pid not in stable:
                    continue
                if custody.carries(pid, entry) and custody.birth(pid) == created:
                    try:
                        os.kill(pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass
                else:
                    custody.signal_holder(pid, created, owner.name, expected, signal.SIGKILL)
            return stable
        time.sleep(SETTLE_POLL)


def fork_observable():
    """Kernel process events report forks on macOS; elsewhere every package's children are scanned."""
    return sys.platform == "darwin"


def start_offset(environment, started):
    """Seconds since the single monotonic stage origin, or None when unavailable or invalid."""
    raw = environment.get("PW_TEST_STAGE_STARTED_MONOTONIC")
    if raw is None:
        return None
    try:
        origin = float(raw)
    except (TypeError, ValueError):
        return None
    if not (math.isfinite(origin) and math.isfinite(started) and started >= origin):
        return None
    return round(started - origin, 3)


def emit(events, value):
    line = (json.dumps(value, separators=(",", ":")) + "\n").encode()
    descriptor = os.open(events, os.O_WRONLY | os.O_APPEND | os.O_CREAT, 0o600)
    try:
        os.write(descriptor, line)
    finally:
        os.close(descriptor)


def package_name(directory, module_root):
    """Import path of the package whose test binary runs in `directory`."""
    module = next((line.split()[1] for line in (Path(module_root) / "go.mod").read_text().splitlines()
                   if line.startswith("module ")), None)
    relative = Path(os.path.realpath(directory)).relative_to(os.path.realpath(module_root)).as_posix()
    return module if relative == "." else f"{module}/{relative}"


def failure_report(events, package, output):
    directory = Path(events).with_name(Path(events).name.removesuffix("-events.jsonl") + "-failures")
    directory.mkdir(exist_ok=True)
    path = directory / (package.replace("/", "__") + ".log")
    text = output.decode("utf-8", "replace").replace("\x16", "")
    path.write_text(text)
    tests = []
    for line in text.splitlines():
        match = FAILED_TEST.match(line)
        if match and (match.group(1) or match.group(2)) not in tests:
            tests.append(match.group(1) or match.group(2))
    return {"output": str(path), "tests": tests[:MAX_FAILED_TESTS]}


def main():
    binary, *arguments = sys.argv[1:]
    environment = dict(os.environ)
    child_environment = {key: value for key, value in environment.items() if key not in CONTROL_ENV}
    started = time.monotonic()
    arguments, report_at = bounded(arguments, environment, started)
    if report_at is not None:
        # testutil.WaitDeadline gives up this long before the Go timeout, when the report is asked for.
        child_environment[backstop.REPORT_ENV] = str(backstop.REPORT_SECONDS)
    events = environment.get("PW_TEST_STAGE_EVENTS")
    if not events:
        os.execve(binary, [binary, *arguments], child_environment)
    package = package_name(os.getcwd(), environment["PW_TEST_MODULE_ROOT"])
    starts = environment.get("PW_TEST_PACKAGE_STARTS")
    from verification_lifecycle.package_workers import binary_limits
    from verification_resources import bounded_environment
    workers, arguments = binary_limits(environment, package, arguments)
    child_environment.update(GOMAXPROCS=str(workers), GO_TEST_PARALLEL=str(workers))
    child_environment = bounded_environment(child_environment, workers)
    child_environment.setdefault(wait_advisory.QUIET_ENV, str(QUIET_SECONDS))
    child_environment.setdefault(wait_advisory.SAMPLE_ENV, str(SAMPLE_SECONDS))
    stage_id = environment.get("PW_TEST_STAGE_ID", "")
    advisories_file = wait_advisory.advisory_path(events)

    def publish_advisory(parsed):
        record = wait_advisory.build_record(parsed, stage=stage_id, package=package, workers=workers)
        try:
            emit(advisories_file, record)
        except OSError:
            pass
    race = environment.get("PW_TEST_RACE") == "1"
    heap_limit = budget(package)
    limit = budget(package, race)
    entry = f"{OWNER_ENV}={os.getpid()}-{os.urandom(8).hex()}"
    scan = {}
    cpu = {}

    def settle():
        scan_started = time.monotonic()
        try:
            return settle_package_children(owner, entry)
        finally:
            scan["seconds"] = round(time.monotonic() - scan_started, 3)

    scratch = go_scratch.binary_scratch(environment, package, child_environment, race)
    with scratch as (binary_env, placement), tempfile.NamedTemporaryFile(
            prefix="package-child-", dir=environment["PW_TEST_SCRATCH_ROOT"]) as owner:
        if starts:
            record = {"package": package, "workers": workers}
            offset = start_offset(environment, time.monotonic())
            if offset is not None:
                record["start_offset"] = offset
            emit(starts, record)
        status, output, forked, resource_limit, leaked, memory = execute(
            binary, arguments, {**runtime_environment(binary_env, heap_limit), OWNER_ENV: entry.partition("=")[2]},
            owner, fork_observable(), settle, limit, report_at, cpu=cpu, on_advisory=publish_advisory)
        filesystems = go_scratch.scratch_filesystems(binary_env["TMPDIR"]) if "TMPDIR" in binary_env else None
    elapsed = time.monotonic() - started
    code = os.waitstatus_to_exitcode(status)
    if resource_limit:
        code = 1
        diagnostic = (f"\npackage resource budget exceeded: {package}: "
                      f"{resource_limit['measured_bytes']} bytes RSS > {resource_limit['limit_bytes']}\n").encode()
        output += diagnostic
        write_all(diagnostic)
    if leaked:
        code = 1
        leaked_names = ", ".join(f"{name} (pid {pid})" for pid, name in leaked.items())
        diagnostic = f"\npackage left child processes: {package}: {leaked_names}\n".encode()
        output += diagnostic
        write_all(diagnostic)
    event = {"package": package, "exit_code": code, "elapsed": round(elapsed, 3), "forked": forked, "cpu": cpu}
    if filesystems is not None:
        event["filesystems"] = filesystems
    if "PW_TEST_PACKAGE_WORKERS" in environment:
        event["gomaxprocs"] = int(child_environment["GOMAXPROCS"])
    event["scratch"] = placement
    if scan:
        event["child_scan_seconds"] = scan["seconds"]
    if memory:
        event["memory"] = memory
    if resource_limit:
        event["resource_limit"] = resource_limit
    if code != 0:
        event.update(failure_report(events, package, output))
    emit(events, event)
    if code < 0:
        signal.signal(-code, signal.SIG_DFL)
        os.kill(os.getpid(), -code)
    return code


if __name__ == "__main__":
    sys.exit(main())
