"""Package selection for an unscoped Go benchmark run."""
from pathlib import PurePosixPath
import sys

from verification_plan import catalog


def packages(files):
    # A targeted run also compiles packages that do not yet declare a benchmark.
    discovered = {"./" + PurePosixPath(path).parent.as_posix() for path in files}
    if not discovered:
        raise ValueError("no packages with benchmarks found")
    for lane in catalog()["ci"].values():
        if "nightly" in lane["profiles"] and "perf:bench" in lane["targets"]:
            discovered.update(lane.get("arguments", []))
    return sorted(discovered)


if __name__ == "__main__":
    print(*packages(sys.stdin.read().splitlines()), sep="\n")
