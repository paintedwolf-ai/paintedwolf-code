"""A verification run's one time limit, as its watchdog enforces it and as each Go test binary sees it.

Times are `time.monotonic()` instants, which every process on the host shares.
"""

# The run's deadline, so preparation and every test binary count against one budget.
DEADLINE_ENV = "PW_TEST_WATCHDOG_DEADLINE"
# Time for pending waits to print before the stacks. A binary sees it in REPORT_ENV, so a wait bounded by
# its test deadline gives up and reports at the same moment.
REPORT_SECONDS = 2
REPORT_ENV = "PW_TEST_REPORT_SECONDS"
# A binary's own Go timeout falls this long before the watchdog, so Go's timeout stacks print and the
# exec wrapper settles the package's children before the watchdog signals anything.
BINARY_LEAD_SECONDS = 30
# Go durations are signed nanoseconds.
GO_DURATION_LIMIT_SECONDS = (1 << 63) / 1_000_000_000


def positive_seconds(value):
    seconds = float(value)
    if not 0 < seconds < GO_DURATION_LIMIT_SECONDS:
        raise ValueError("watchdog timeout must be a positive duration representable in nanoseconds")
    return seconds


def run_deadline(timeout, environ, now):
    """When the watchdog acts: the budget from now, or an inherited earlier deadline."""
    deadline = now + positive_seconds(timeout)
    if environ.get(DEADLINE_ENV):
        deadline = min(deadline, positive_seconds(environ[DEADLINE_ENV]))
    return positive_seconds(deadline)


def binary_timeout(environ, now):
    """The Go test timeout for a binary starting now, or None when the watchdog alone bounds it."""
    if not environ.get(DEADLINE_ENV):
        return None
    left = positive_seconds(environ[DEADLINE_ENV]) - now - BINARY_LEAD_SECONDS
    return left if left > REPORT_SECONDS else None
