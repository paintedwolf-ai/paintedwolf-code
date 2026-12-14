"""Portable high file-descriptor allocation for POSIX scheduler tests."""

import errno
import os

if os.name != "nt":
    import fcntl
    import resource


def high_fd_candidates(preferred: int, soft_limit: int, *, headroom: int = 16, floor: int = 32) -> tuple[int, ...]:
    """Return descending F_DUPFD floors below soft_limit while staying above low descriptors."""
    if soft_limit == resource.RLIM_INFINITY or soft_limit <= 0:
        return (max(preferred, floor),)
    upper = max(1, soft_limit - 1)
    effective_floor = min(floor, max(1, soft_limit // 2), upper)
    start = min(max(preferred, effective_floor), max(effective_floor, soft_limit - headroom), upper)
    candidates = list(range(start, effective_floor - 1, -headroom))
    if candidates[-1] != effective_floor:
        candidates.append(effective_floor)
    return tuple(candidates)


def dup_high_fd(source_fd: int, preferred: int = 400, *, headroom: int = 16, floor: int = 32) -> int:
    """Duplicate source_fd to a high descriptor below RLIMIT_NOFILE without changing process limits."""
    soft_limit, _ = resource.getrlimit(resource.RLIMIT_NOFILE)
    last_error = None
    for minimum in high_fd_candidates(preferred, soft_limit, headroom=headroom, floor=floor):
        try:
            return fcntl.fcntl(source_fd, fcntl.F_DUPFD, minimum)
        except OSError as error:
            if error.errno not in (errno.EMFILE, errno.EINVAL):
                raise
            last_error = error
    raise last_error
