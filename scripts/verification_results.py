"""Structured package evidence from a Go digest's exact invocation."""

import json
from pathlib import Path
import sys

from verification_state import write_json

# Go emits elapsed work for executed tests. A skipped test also closes a result.
GO_EXECUTED_ACTIONS = ("pass", "fail")
GO_TERMINAL_ACTIONS = (*GO_EXECUTED_ACTIONS, "skip")


def package_results(raw, process_code, digest_code):
    packages, seen, paused, elapsed = {}, set(), set(), {}
    for line in raw.splitlines():
        try:
            event = json.loads(line)
        except (ValueError, TypeError):
            continue
        if not isinstance(event, dict):
            continue
        package, test, action = event.get("Package"), event.get("Test"), event.get("Action")
        if not isinstance(package, str) or not package:
            continue
        if not test:
            if action in GO_TERMINAL_ACTIONS:
                packages[package] = action
            continue
        seen.add((package, test))
        if action == "pause":
            paused.add((package, test))
        elif action in GO_TERMINAL_ACTIONS:
            elapsed[package, test] = elapsed.get((package, test), 0) + event.get("Elapsed", 0)

    def outside_other_tests(package, test):
        """A test's clock runs while it waits for a subtest, unless that subtest paused to run beside others."""
        parent = test
        while "/" in parent:
            parent = parent.rpartition("/")[0]
            if (package, parent) in seen:
                return (package, test) in paused and outside_other_tests(package, parent)
        return True

    tests = {}
    for (package, test), seconds in elapsed.items():
        if outside_other_tests(package, test):
            tests[package] = tests.get(package, 0) + seconds
    # Only normal test exits establish package outcomes.
    valid = bool(packages) and process_code in {0, 1} and digest_code in {0, 1}
    if process_code != 0 or digest_code != 0:
        valid = valid and "fail" in packages.values()
    return {"process_exit_code": process_code, "digest_exit_code": digest_code,
            "completed": valid, "packages": packages, "test_seconds": tests}


def main():
    output, raw, process_code, digest_code, manifest = sys.argv[1:]
    result = package_results(Path(raw).read_text(errors="replace"), int(process_code), int(digest_code))
    result["invocation"] = json.loads(Path(manifest).read_text())
    write_json(output, result)


if __name__ == "__main__":
    main()
