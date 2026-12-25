"""Portable high file-descriptor allocation for POSIX scheduler tests."""

import os

if os.name != "nt":
    import fcntl
    import resource

_MIN_HIGH_FD = 64
_TOP_HEADROOM = 16


def high_fd_floor(preferred: int, soft_limit: int) -> int:
    """Choose a high F_DUPFD floor strictly below soft_limit, failing if no safe high range exists."""
    if soft_limit == resource.RLIM_INFINITY or soft_limit <= 0:
        return max(preferred, _MIN_HIGH_FD)
    if soft_limit <= _MIN_HIGH_FD:
        raise RuntimeError(f"RLIMIT_NOFILE soft limit {soft_limit} is too low to reserve a high descriptor")
    return min(max(preferred, _MIN_HIGH_FD), max(_MIN_HIGH_FD, soft_limit - _TOP_HEADROOM))


def dup_high_fd(source_fd: int, preferred: int = 400) -> int:
    """Duplicate source_fd to a high descriptor below RLIMIT_NOFILE without changing process limits."""
    soft_limit, _ = resource.getrlimit(resource.RLIMIT_NOFILE)
    minimum = high_fd_floor(preferred, soft_limit)
    return fcntl.fcntl(source_fd, fcntl.F_DUPFD, minimum)
