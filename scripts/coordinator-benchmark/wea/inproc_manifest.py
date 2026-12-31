"""Helpers to bind in-process WEA manifests to executed Go test JSON results."""

from __future__ import annotations

import argparse
import json
import pathlib
import sys
from typing import Any, Iterable

LYCAON_MODULE_PATH = "github.com/lycaon/lycaon"

INPROC_MANIFEST_FILES = (
    "tb05_inproc_manifest.json",
    "tb06_inproc_manifest.json",
    "tb07_inproc_manifest.json",
)


def normalize_go_selector(selector: str) -> tuple[str, str | None]:
    """Return canonical (parent, child_or_none) from a Go -run selector."""
    parts = [seg.strip().lstrip("^").rstrip("$") for seg in selector.split("/") if seg.strip()]
    if not parts:
        raise ValueError(f"empty Go test selector: {selector!r}")
    parent = parts[0]
    child = "/".join(parts[1:]) if len(parts) > 1 else None
    return parent, child


def normalize_go_package(pkg: str) -> str:
    """Normalize a relative ./pkg path to its full Go module import path."""
    cleaned = pkg.strip()
    if not cleaned:
        return ""
    if cleaned.startswith("./"):
        return f"{LYCAON_MODULE_PATH}/{cleaned[2:]}"
    if cleaned == ".":
        return LYCAON_MODULE_PATH
    return cleaned


def manifest_slots(manifest: dict[str, Any]) -> list[dict[str, Any]]:
    """Return the list of scheduled in-process slots from a TB05/TB06/TB07 manifest."""
    if "scheduled_slots" in manifest:
        return list(manifest["scheduled_slots"])
    if "slots" in manifest:
        return list(manifest["slots"])
    return []


def manifest_default_package(manifest: dict[str, Any]) -> str:
    """Return the manifest-level Go package if declared."""
    owner = manifest.get("product_owner_source")
    if isinstance(owner, dict) and owner.get("go_package"):
        return normalize_go_package(str(owner["go_package"]))
    return ""


def parse_go_test_json_with_packages(
    raw_lines: Iterable[str],
) -> tuple[dict[str, dict[str, str]], set[str]]:
    """Parse `go test -json` JSONL into ({pkg: {test: terminal_action}}, executed_packages)."""
    results: dict[str, dict[str, str]] = {}
    executed_packages: set[str] = set()
    for line in raw_lines:
        text = line.strip()
        if not text or not text.startswith("{"):
            continue
        try:
            event = json.loads(text)
        except json.JSONDecodeError:
            continue
        if not isinstance(event, dict):
            continue
        pkg = normalize_go_package(str(event.get("Package") or ""))
        if not pkg:
            continue
        executed_packages.add(pkg)
        test_name = str(event.get("Test") or "").strip()
        action = str(event.get("Action") or "").strip()
        if not test_name or action not in {"pass", "fail", "skip"}:
            continue
        results.setdefault(pkg, {})[test_name] = action
    return results, executed_packages


def parse_go_test_json(raw_lines: Iterable[str]) -> dict[str, dict[str, str]]:
    """Parse `go test -json` JSONL records into {package: {full_test_name: terminal_action}}."""
    results, _ = parse_go_test_json_with_packages(raw_lines)
    return results


def bind_manifest_to_go_results(
    manifest: dict[str, Any],
    results_by_pkg: dict[str, dict[str, str]],
    *,
    only_packages: set[str] | None = None,
) -> list[str]:
    """Verify every manifest slot's full parent and child test name passed in executed Go results."""
    default_pkg = manifest_default_package(manifest)
    slots = manifest_slots(manifest)
    if not slots:
        return ["manifest declares zero in-process slots"]

    violations: list[str] = []
    for slot in slots:
        slot_id = str(slot.get("slot_id") or "<unknown>")
        selector = str(slot.get("go_test_selector") or "").strip()
        if not selector:
            violations.append(f"{slot_id}: missing go_test_selector")
            continue
        parent, child = normalize_go_selector(selector)
        pkg = normalize_go_package(str(slot.get("go_package") or default_pkg))
        if not pkg:
            violations.append(f"{slot_id}: missing go_package for selector {selector}")
            continue
        if only_packages is not None and pkg not in only_packages:
            continue
        pkg_results = results_by_pkg.get(pkg, {})
        parent_action = pkg_results.get(parent)
        if parent_action != "pass":
            violations.append(
                f"{slot_id}: parent test {pkg}:{parent} action={parent_action or 'missing'}, want pass"
            )
            continue
        if child is not None:
            full_name = f"{parent}/{child}"
            child_action = pkg_results.get(full_name)
            if child_action != "pass":
                violations.append(
                    f"{slot_id}: subtest {pkg}:{full_name} action={child_action or 'missing'}, want pass"
                )
    return violations


def verify_inproc_go_results(
    manifest_paths: Iterable[pathlib.Path | str],
    go_json_path: pathlib.Path | str,
    *,
    executed_only: bool = False,
) -> None:
    """Bind manifest slots to executed `go test -json` results; raise AssertionError on missing file or mismatch."""
    results_path = pathlib.Path(go_json_path)
    if not results_path.is_file():
        raise AssertionError(f"missing executed Go test JSON receipt: {results_path}")
    results_by_pkg, executed_packages = parse_go_test_json_with_packages(
        results_path.read_text(encoding="utf-8").splitlines()
    )
    only_packages = executed_packages if executed_only else None
    failures: list[str] = []
    for manifest_path in manifest_paths:
        path = pathlib.Path(manifest_path)
        manifest = json.loads(path.read_text(encoding="utf-8"))
        for violation in bind_manifest_to_go_results(
            manifest, results_by_pkg, only_packages=only_packages
        ):
            failures.append(f"{path.name}: {violation}")
    if failures:
        raise AssertionError("in-process manifest Go result binding failed:\n" + "\n".join(failures))


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("go_json_path", help="Path to `go test -json` output file")
    parser.add_argument(
        "--executed-only",
        action="store_true",
        help="Check only manifest slots whose Go package appears in the JSON output",
    )
    args = parser.parse_args(argv)
    wea_dir = pathlib.Path(__file__).resolve().parent
    manifests = [wea_dir / name for name in INPROC_MANIFEST_FILES]
    try:
        verify_inproc_go_results(manifests, args.go_json_path, executed_only=args.executed_only)
    except AssertionError as exc:
        print(str(exc), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
