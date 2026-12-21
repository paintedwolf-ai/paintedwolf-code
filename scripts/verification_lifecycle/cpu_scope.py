"""Bound a reservation's descendants without moving its supervisor or transferring custody."""

from functools import cache
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import uuid


ROOT = Path("/sys/fs/cgroup")
PREFIX = "pw-verification-"


def membership(pid):
    for line in Path(f"/proc/{pid}/cgroup").read_text().splitlines():
        if line.startswith("0::/"):
            path = Path(line[4:])
            if ".." not in path.parts and not path.is_absolute():
                return ROOT / path
    raise ValueError("No unified cgroup membership")


def quota(pid, unit):
    group = membership(pid)
    if group.name != unit:
        raise ValueError("The process did not enter its assigned CPU scope")
    return group / "cpu.max"


def effective(path, workers):
    limit, period = path.read_text().split()
    return limit != "max" and int(limit) == int(period) * workers


def enter(unit, workers, command):
    """Exec only after the kernel reports the promised limit, including for the capability probe."""
    if not effective(quota("self", unit), workers):
        raise ValueError("CPU quota differs from the reservation")
    if command:
        os.execvp(command[0], command)


def launch(binary, unit, workers, command):
    # Scope mode execs in place, preserving the lease descriptors, process group and working directory.
    return [binary, "--user", "--scope", "--collect", "--quiet", "--expand-environment=no",
            f"--unit={unit}", f"--property=CPUQuota={workers * 100}%", "--",
            sys.executable, "-I", "-B", str(Path(__file__).resolve()), unit, str(workers), *command]


def unbounded_session(group, uid):
    """Never move work out of a containing job. Only a bare login session shares the user's slice."""
    if group.parent != ROOT / "user.slice" / f"user-{uid}.slice" or not re.fullmatch(r"session-\d+\.scope", group.name):
        return False
    for path in group.iterdir():
        if path.suffix not in (".max", ".high"):
            continue
        values = path.read_text().split()
        if values and values[0] != "max":
            return False
    return True


def delegated(binary):
    if not binary or not (ROOT / "cgroup.controllers").is_file():
        return False
    try:
        # A nested queue cannot move a workload out of the outer reservation.
        if not unbounded_session(membership("self"), os.getuid()):
            return False
        probe = launch(binary, PREFIX + uuid.uuid4().hex + ".scope", 1, [])
        result = subprocess.run(probe, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                stderr=subprocess.DEVNULL, timeout=5)
        return result.returncode == 0
    except (OSError, ValueError, subprocess.TimeoutExpired):
        return False


@cache
def controller():
    """Only a delegated v2 CPU controller supports process limits. Other hosts stay cooperative."""
    adapters = {"linux": "systemd-run", "darwin": None, "win32": None}
    if os.environ.get("PW_TEST_HOST") == "dedicated":
        return None
    tool = adapters.get(sys.platform)
    binary = shutil.which(tool) if tool else None
    return binary if delegated(binary) else None


def bounded_command(command, workers, entry):
    binary = controller()
    if not binary:
        return command
    unit = PREFIX + uuid.uuid4().hex + ".scope"
    entry["cpu_scope"] = unit
    return launch(binary, unit, workers, command)


def reduce_quota(entry, remaining):
    """Hold the original grant unless the exact producer's cgroup accepted the smaller one."""
    if "cpu_scope" not in entry:
        return True
    try:
        path = quota(entry["child_pid"], entry["cpu_scope"])
        path.write_text(f"{100000 * remaining} 100000")
        return effective(path, remaining)
    except (OSError, ValueError, KeyError):
        return False


if __name__ == "__main__":
    try:
        enter(sys.argv[1], int(sys.argv[2]), sys.argv[3:])
    except (OSError, ValueError) as error:
        print(f"Cannot start the bounded operation: {error}", file=sys.stderr)
        sys.exit(2)
