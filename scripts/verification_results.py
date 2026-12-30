"""Structured package evidence from a Go digest's exact invocation."""

import argparse
import json
from pathlib import Path
import sys

from verification_state import write_json

# Go emits elapsed work for executed tests. A skipped test also closes a result.
GO_EXECUTED_ACTIONS = ("pass", "fail")
GO_TERMINAL_ACTIONS = (*GO_EXECUTED_ACTIONS, "skip")


def _parse_package_events(events_path):
    if not events_path:
        return {}
    path = Path(events_path)
    if not path.is_file():
        return {}
    events = {}
    for line in path.read_text(errors="replace").splitlines():
        try:
            event = json.loads(line)
        except (ValueError, TypeError):
            continue
        if isinstance(event, dict) and isinstance(event.get("package"), str) and isinstance(event.get("exit_code"), int):
            events[event["package"]] = event["exit_code"]
    return events


def _stderr_bytes(stderr_path):
    if not stderr_path:
        return None
    path = Path(stderr_path)
    if not path.is_file():
        return 0
    return path.stat().st_size


def package_results(
    raw,
    process_code,
    digest_code,
    *,
    stderr_path=None,
    events_path=None,
    go_pgid=None,
    watchdog_alive=None,
    timeout_flag_present=None,
):
    packages = {}
    for line in raw.splitlines():
        try:
            event = json.loads(line)
        except (ValueError, TypeError):
            continue
        if not isinstance(event, dict):
            continue
        package = event.get("Package")
        if isinstance(package, str) and package and not event.get("Test") and event.get("Action") in GO_TERMINAL_ACTIONS:
            packages[package] = event["Action"]
    # Only normal test exits establish package outcomes.
    valid = bool(packages) and process_code in {0, 1} and digest_code in {0, 1}
    if process_code != 0 or digest_code != 0:
        valid = valid and "fail" in packages.values()
    result = {
        "process_exit_code": process_code,
        "digest_exit_code": digest_code,
        "completed": valid,
        "packages": packages,
    }
    if process_code != 0 and "fail" not in packages.values():
        diagnostics = {
            "go_stderr_bytes": _stderr_bytes(stderr_path),
            "package_events": _parse_package_events(events_path),
        }
        if go_pgid is not None:
            diagnostics["go_pgid"] = go_pgid
        if watchdog_alive is not None:
            diagnostics["watchdog_alive_before_reap"] = watchdog_alive
        if timeout_flag_present is not None:
            diagnostics["timeout_flag_present"] = timeout_flag_present
        result["process_diagnostics"] = diagnostics
    return result


def _parse_optional_int(value):
    if value is None or value == "":
        return None
    return int(value)


def _parse_optional_bool(value):
    if value is None or value == "":
        return None
    return value == "1"


def main(argv=None):
    parser = argparse.ArgumentParser()
    parser.add_argument("output")
    parser.add_argument("raw")
    parser.add_argument("process_code", type=int)
    parser.add_argument("digest_code", type=int)
    parser.add_argument("manifest")
    parser.add_argument("--stderr-file", default=None)
    parser.add_argument("--events-file", default=None)
    parser.add_argument("--go-pgid", default=None)
    parser.add_argument("--watchdog-alive", default=None)
    parser.add_argument("--timeout-flag", default=None)
    args = parser.parse_args(sys.argv[1:] if argv is None else argv)

    result = package_results(
        Path(args.raw).read_text(errors="replace"),
        args.process_code,
        args.digest_code,
        stderr_path=args.stderr_file,
        events_path=args.events_file,
        go_pgid=_parse_optional_int(args.go_pgid),
        watchdog_alive=_parse_optional_bool(args.watchdog_alive),
        timeout_flag_present=_parse_optional_bool(args.timeout_flag),
    )
    result["invocation"] = json.loads(Path(args.manifest).read_text())
    write_json(args.output, result)


if __name__ == "__main__":
    main()
