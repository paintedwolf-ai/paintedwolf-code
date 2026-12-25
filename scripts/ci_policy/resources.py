"""Per-test-process resident-memory ceiling, independent of runner-wide OOM."""
import json
import os
from pathlib import Path
import time

POLICY = Path(__file__).with_name('resources.json')
# Leaves room for stacks, cgo, and runtime metadata that GOMEMLIMIT does not govern.
SOFT_LIMIT_PERCENT = 80


def budget(package, race=False):
    """The package's ceiling in bytes; a race build gets the declared multiple of it, since the
    detector's shadow memory and instrumented heap are overhead, not retained test state."""
    policy = json.loads(POLICY.read_text())
    value = policy['packages'].get(package, policy['default'])
    if type(value.get('rss_mib')) is not int or value['rss_mib'] < 64:
        raise ValueError('package RSS budget must be an integer of at least 64 MiB')
    scale = policy['race_scale'] if race else 1
    if type(scale) not in (int, float) or not 1 <= scale <= 4:
        raise ValueError('race_scale must be a number between 1 and 4')
    return int(value['rss_mib'] * 1024 * 1024 * scale)


def race_worker_cap(packages):
    """Return the smallest declared race worker cap among the selected packages."""
    entries = json.loads(POLICY.read_text())['packages']
    caps = []
    for package in packages:
        entry = entries.get(package, {})
        if 'race_worker_cap' not in entry:
            continue
        cap = entry['race_worker_cap']
        if type(cap) is not int or cap < 1:
            raise ValueError(f'{package}: race_worker_cap must be a positive integer')
        caps.append(cap)
    return min(caps, default=None)


def runtime_environment(environment, limit):
    """Give the Go runtime a soft limit below the ceiling, so collector slack is not mistaken for growth."""
    if 'GOMEMLIMIT' in environment:
        return environment
    return {**environment, 'GOMEMLIMIT': str(limit * SOFT_LIMIT_PERCENT // 100)}


def proc_status_memory(pid):
    """Read per-PID (VmRSS, VmHWM) in bytes from /proc/<pid>/status; missing fields are None."""
    try:
        fields = dict(line.split(':', 1) for line in Path(f'/proc/{pid}/status').read_text().splitlines() if ':' in line)
    except OSError:
        return None, None
    values = []
    for key in ('VmRSS', 'VmHWM'):
        parts = fields.get(key, '').split()
        values.append(int(parts[0]) * 1024 if parts and parts[0].isdigit() else None)
    return tuple(values)


def executable(pid):
    try:
        return os.readlink(f'/proc/{pid}/exe')
    except OSError:
        return None


def child_processes(pid):
    """A thread's children file is gone once the thread or process ended."""
    try:
        threads = os.listdir(f'/proc/{pid}/task')
    except OSError:
        return []
    children = []
    for thread in threads:
        try:
            with open(f'/proc/{pid}/task/{thread}/children') as listed:
                children.extend(map(int, listed.read().split()))
        except OSError:
            continue
    return children


def test_processes(root):
    """The test binary's process and those below it that run the same binary: a test may restart its own
    binary to get a process of its own. Tools a test starts are not test processes."""
    program, found, waiting = executable(root), [root], [root]
    while waiting:
        for child in child_processes(waiting.pop()):
            waiting.append(child)
            if program is not None and executable(child) == program:
                found.append(child)
    return found


class Monitor:
    """Holds every test process of a package to its ceiling, each by itself."""

    def __init__(self, pid, limit):
        self.pid, self.limit = pid, limit
        self.peak = None
        self.hwm = None
        self.next_sample = 0
        self.violation = None

    def observe(self):
        """Returns the processes over the ceiling. The kernel keeps each one's largest size, so growth
        between two samples counts too."""
        over = {}
        for pid in test_processes(self.pid):
            rss, hwm = proc_status_memory(pid)
            if rss is not None:
                self.peak = rss if self.peak is None else max(self.peak, rss)
            if hwm is not None:
                self.hwm = hwm if self.hwm is None else max(self.hwm, hwm)
            reached = max(rss or 0, hwm or 0)
            if reached > self.limit:
                over[pid] = reached
        if over and self.violation is None:
            self.violation = {'kind': 'package_rss', 'measured_bytes': max(over.values()), 'limit_bytes': self.limit}
        return list(over)

    def sample(self):
        now = time.monotonic()
        if now < self.next_sample:
            return []
        self.next_sample = now + 0.5
        return self.observe()

    def finalize(self):
        """Return the largest per-PID peak RSS seen in one test process, after exit.

        Linux wait4(2) uses RUSAGE_BOTH and includes reaped descendants, so receipts use per-PID
        /proc/<pid>/status observations labelled as lower bounds rather than cross-process rusage.
        """
        if self.hwm is not None:
            peak, source = self.hwm, 'proc_vmhwm'
        elif self.peak is not None:
            peak, source = self.peak, 'proc_vmrss'
        else:
            return {'peak_bytes': None, 'limit_bytes': self.limit, 'ratio': None,
                    'source': 'unavailable', 'lower_bound': False}
        return {'peak_bytes': peak, 'limit_bytes': self.limit, 'ratio': round(peak / self.limit, 4),
                'source': source, 'lower_bound': True}
