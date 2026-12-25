"""Structured package evidence from a Go digest's exact invocation."""

from datetime import datetime
import json
from pathlib import Path
import sys

from verification_state import write_json

# Go emits elapsed work for executed tests. A skipped test also closes a result.
GO_EXECUTED_ACTIONS = ("pass", "fail")
GO_TERMINAL_ACTIONS = (*GO_EXECUTED_ACTIONS, "skip")


def instant(event):
    """Seconds of an event's own time stamp, or None."""
    try:
        return datetime.fromisoformat(event["Time"]).timestamp()
    except (KeyError, TypeError, ValueError):
        return None


def test_work(events):
    """The time a package's tests took one by one. A test's clock runs while it waits for a serial subtest
    and for the parallel tests below that. Those have clocks of their own, so the wait for them comes off."""
    known, paused, started, waited, work = {event["Test"] for event in events}, set(), {}, {}, 0
    for event in events:
        test, action, own = event["Test"], event["Action"], event.get("Elapsed", 0)
        if action == "run":
            started[test] = instant(event)
        elif action == "pause":
            paused.add(test)
        elif action in GO_TERMINAL_ACTIONS:
            beside = test in paused
            paused.discard(test)
            above = [test[:at] for at, letter in enumerate(test) if letter == "/" and test[:at] in known]
            if beside or not above:
                work += own
            elif waited.pop(test, False) and (start := started.get(test)) and (end := instant(event)):
                work -= max(0, end - start - own)
            if beside:
                waited.update(dict.fromkeys(above, True))
    return work


def package_results(raw, process_code, digest_code):
    packages, tests = {}, {}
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
        if test and action in ("run", "pause", *GO_TERMINAL_ACTIONS):
            tests.setdefault(package, []).append(event)
        elif not test and action in GO_TERMINAL_ACTIONS:
            packages[package] = action
    # Only normal test exits establish package outcomes.
    valid = bool(packages) and process_code in {0, 1} and digest_code in {0, 1}
    if process_code != 0 or digest_code != 0:
        valid = valid and "fail" in packages.values()
    return {"process_exit_code": process_code, "digest_exit_code": digest_code,
            "completed": valid, "packages": packages,
            "test_seconds": {package: test_work(events) for package, events in tests.items()}}


def main():
    output, raw, process_code, digest_code, manifest = sys.argv[1:]
    result = package_results(Path(raw).read_text(errors="replace"), int(process_code), int(digest_code))
    result["invocation"] = json.loads(Path(manifest).read_text())
    write_json(output, result)


if __name__ == "__main__":
    main()
