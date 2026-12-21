"""Package selection for an unscoped Go benchmark run."""
from pathlib import PurePosixPath
import sys

from ci_policy.hosted_plan import benchmarks_in_discovery
from verification_plan import catalog


def packages(files):
    # A targeted run also compiles packages that do not yet declare a benchmark.
    discovered = {"./" + PurePosixPath(path).parent.as_posix() for path in files}
    if not discovered:
        raise ValueError("no packages with benchmarks found")
    for lane in catalog()["ci"].values():
        discovered.update(benchmarks_in_discovery(lane, "nightly"))
    return sorted(discovered)


if __name__ == "__main__":
    print(*packages(sys.stdin.read().splitlines()), sep="\n")
