"""Go test stage event watching, package failure discovery, and wait-advisory reading."""

import json
from pathlib import Path

from verification_lifecycle import wait_advisory
from verification_lifecycle.package_workers import PackageTail


def read_events(path):
    """The last outcome each package's test binary reported in a stage."""
    outcomes = {}
    try:
        text = Path(path).read_text(errors="replace")
    except FileNotFoundError:
        return outcomes
    for line in text.splitlines():
        try:
            event = json.loads(line)
        except ValueError:
            continue
        if isinstance(event, dict) and event.get("type") != wait_advisory.RECORD_TYPE and isinstance(event.get("package"), str):
            outcomes[event["package"]] = event
    return outcomes


class StageEvents:
    """Package failures a running Go stage reports before its digest completes."""

    def __init__(self, events, raw, packages=()):
        self.paths = {"events": Path(events), "raw": Path(raw)}
        self.fixed_packages = bool(packages)
        self.tail = PackageTail(packages)
        self.paths["starts"] = Path(events).with_suffix(".starts")
        self.paths["advisories"] = wait_advisory.advisory_path(events)
        self.offsets = dict.fromkeys(self.paths, 0)
        self.partial = dict.fromkeys(self.paths, b"")
        self.known = {}

    def lines(self, source):
        try:
            with self.paths[source].open("rb") as stream:
                stream.seek(self.offsets[source])
                data = stream.read()
        except FileNotFoundError:
            return []
        self.offsets[source] += len(data)
        complete, _, self.partial[source] = (self.partial[source] + data).rpartition(b"\n")
        values = []
        for line in complete.splitlines():
            try:
                value = json.loads(line)
            except ValueError:
                continue
            if isinstance(value, dict):
                values.append(value)
        return values

    def failures(self):
        """Packages newly known to have failed, each with every detail read so far. A test binary's failing
        exit, a terminal package failure, or a build failure establishes the failure; a signal is an
        interruption, not a result. The wrapper's event and Go's terminal event can arrive in separate reads."""
        fresh = set()
        for event in self.lines("events"):
            if isinstance(event.get("package"), str) and type(event.get("exit_code")) is int and event["exit_code"] > 0:
                self.known[event["package"]] = {
                    key: event[key] for key in ("output", "tests", "resource_limit", "memory", "scratch") if key in event
                }
                fresh.add(event["package"])
        for event in self.lines("starts"):
            if not self.fixed_packages and isinstance(event.get("packages"), list):
                packages = [p for p in event["packages"] if isinstance(p, str) and p]
                if packages:
                    self.tail = PackageTail(packages)
                continue
            self.tail.started(event.get("package"), event.get("workers"))
        for event in self.lines("raw"):
            self.tail.observe(event)
            if event.get("Action") == "fail" and isinstance(event.get("Package"), str) and not event.get("Test"):
                package, detail = event["Package"], {}
            elif event.get("Action") == "build-fail" and isinstance(event.get("ImportPath"), str):
                package, detail = event["ImportPath"].split(" [", 1)[0], {"build_failed": True}
            else:
                continue
            if package not in self.known:
                self.known[package] = detail
                fresh.add(package)
        return {package: self.known[package] for package in fresh}

    def wait_advisories(self):
        return [event for event in self.lines("advisories")
                if event.get("type") == wait_advisory.RECORD_TYPE and isinstance(event.get("package"), str)]
