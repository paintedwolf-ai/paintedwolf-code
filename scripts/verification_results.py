"""Structured package evidence from a Go digest's exact invocation."""

import json
from pathlib import Path
import sys

from verification_state import write_json

# Go emits elapsed work for executed tests. A skipped test also closes a result.
GO_EXECUTED_ACTIONS = ("pass", "fail")
GO_TERMINAL_ACTIONS = (*GO_EXECUTED_ACTIONS, "skip")
REQUIRED_CHILDREN_MANIFESTS = ("scripts/coordinator-benchmark/wea/tb06_inproc_manifest.json",)


def _selector_to_test_name(selector):
    return "/".join(part.removeprefix("^").removesuffix("$") for part in selector.split("/"))


def required_children_by_package(repo_root=None):
    root = Path(repo_root) if repo_root is not None else Path(__file__).resolve().parent.parent
    required = {}
    for rel in REQUIRED_CHILDREN_MANIFESTS:
        path = root / rel
        if not path.is_file():
            continue
        data = json.loads(path.read_text(encoding="utf-8"))
        package = (data.get("product_owner_source") or {}).get("go_package")
        if not isinstance(package, str) or not package:
            continue
        names = []
        for slot in data.get("slots") or ():
            selector = slot.get("go_test_selector") if isinstance(slot, dict) else None
            if isinstance(selector, str) and selector:
                names.append(_selector_to_test_name(selector))
        if names:
            required[package] = tuple(dict.fromkeys([*required.get(package, ()), *names]))
    return required


def is_filtered_go_argv(go_argv):
    if not isinstance(go_argv, list):
        return False
    for arg in go_argv:
        if not isinstance(arg, str):
            continue
        if arg in {"-run", "--run", "-skip", "--skip"} or arg.startswith(("-run=", "--run=", "-skip=", "--skip=")):
            return True
    return False


def is_filtered_run(manifest):
    """Whether a run manifest from test-run-manifest.py records a narrowed Go selection."""
    return isinstance(manifest, dict) and is_filtered_go_argv(manifest.get("effective_go_argv"))


def missing_required_children(events, required_by_package=None, *, filtered=False):
    if filtered:
        return {}
    required = required_children_by_package() if required_by_package is None else required_by_package
    if not required:
        return {}
    packages_seen = set()
    passed_tests = set()
    for event in events:
        if not isinstance(event, dict):
            continue
        package = event.get("Package")
        if not isinstance(package, str) or not package:
            continue
        packages_seen.add(package)
        test = event.get("Test")
        if isinstance(test, str) and test and event.get("Action") == "pass":
            passed_tests.add((package, test))
    missing = {}
    for package, children in required.items():
        if package not in packages_seen:
            continue
        absent = [child for child in children if (package, child) not in passed_tests]
        if absent:
            missing[package] = absent
    return missing


def package_results(raw, process_code, digest_code, *, required_by_package=None, filtered=False):
    events = []
    packages = {}
    for line in raw.splitlines():
        try:
            event = json.loads(line)
        except (ValueError, TypeError):
            continue
        if not isinstance(event, dict):
            continue
        events.append(event)
        package = event.get("Package")
        if isinstance(package, str) and package and not event.get("Test") and event.get("Action") in GO_TERMINAL_ACTIONS:
            packages[package] = event["Action"]
    missing = missing_required_children(events, required_by_package=required_by_package, filtered=filtered)
    for package in missing:
        packages[package] = "fail"
    # Only normal test exits establish package outcomes.
    valid = bool(packages) and process_code in {0, 1} and digest_code in {0, 1}
    if process_code != 0 or digest_code != 0:
        valid = valid and "fail" in packages.values()
    result = {"process_exit_code": process_code, "digest_exit_code": digest_code,
              "completed": valid, "packages": packages}
    if missing:
        result["missing_required_children"] = missing
    return result


def main():
    output, raw, process_code, digest_code, manifest = sys.argv[1:]
    invocation = json.loads(Path(manifest).read_text())
    filtered = is_filtered_run(invocation)
    result = package_results(
        Path(raw).read_text(errors="replace"), int(process_code), int(digest_code), filtered=filtered
    )
    result["invocation"] = invocation
    write_json(output, result)


if __name__ == "__main__":
    main()
