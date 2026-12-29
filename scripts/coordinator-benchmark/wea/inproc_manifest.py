"""Helpers to bind in-process WEA manifests to Go overlay structure and executed Go test results."""

from __future__ import annotations

import json
import pathlib
import re
from typing import Any, Iterable

LYCAON_MODULE_PATH = "github.com/lycaon/lycaon"

_FUNC_TEST_RE = re.compile(r"\bfunc\s+(Test[A-Za-z0-9_]*)\s*\(")
_TRUN_LITERAL_RE = re.compile(r'\bt\.Run\(\s*"([^"]+)"')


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


def parse_go_test_json(raw_lines: Iterable[str]) -> dict[str, dict[str, str]]:
    """Parse `go test -json` JSONL records into {package: {full_test_name: terminal_action}}."""
    results: dict[str, dict[str, str]] = {}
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
        test_name = str(event.get("Test") or "").strip()
        action = str(event.get("Action") or "").strip()
        if not pkg or not test_name or action not in {"pass", "fail", "skip"}:
            continue
        results.setdefault(pkg, {})[test_name] = action
    return results


def bind_manifest_to_go_results(
    manifest: dict[str, Any],
    results_by_pkg: dict[str, dict[str, str]],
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


def _strip_go_comments(src: str) -> str:
    """Replace Go // and /* */ comments with spaces while preserving string literals and newlines."""
    out: list[str] = []
    i = 0
    n = len(src)
    while i < n:
        ch = src[i]
        if ch == "`":
            out.append(ch)
            i += 1
            while i < n and src[i] != "`":
                out.append(src[i])
                i += 1
            if i < n:
                out.append(src[i])
                i += 1
        elif ch == '"':
            out.append(ch)
            i += 1
            while i < n:
                c = src[i]
                out.append(c)
                i += 1
                if c == "\\" and i < n:
                    out.append(src[i])
                    i += 1
                elif c == '"':
                    break
        elif ch == "'":
            out.append(ch)
            i += 1
            while i < n:
                c = src[i]
                out.append(c)
                i += 1
                if c == "\\" and i < n:
                    out.append(src[i])
                    i += 1
                elif c == "'":
                    break
        elif ch == "/" and i + 1 < n and src[i + 1] == "/":
            i += 2
            while i < n and src[i] != "\n":
                out.append(" ")
                i += 1
        elif ch == "/" and i + 1 < n and src[i + 1] == "*":
            i += 2
            while i + 1 < n and not (src[i] == "*" and src[i + 1] == "/"):
                out.append("\n" if src[i] == "\n" else " ")
                i += 1
            i += 2
        else:
            out.append(ch)
            i += 1
    return "".join(out)


def _extract_go_test_bodies(src: str) -> dict[str, str]:
    """Extract {TestFuncName: body_source} from comment-stripped Go source."""
    cleaned = _strip_go_comments(src)
    bodies: dict[str, str] = {}
    n = len(cleaned)
    for m in _FUNC_TEST_RE.finditer(cleaned):
        fn_name = m.group(1)
        pos = m.end()
        # Advance past parameter list to the opening brace of the function body.
        paren_depth = 1
        while pos < n and paren_depth > 0:
            if cleaned[pos] == "(":
                paren_depth += 1
            elif cleaned[pos] == ")":
                paren_depth -= 1
            pos += 1
        while pos < n and cleaned[pos] != "{":
            pos += 1
        if pos >= n:
            continue
        body_start = pos
        brace_depth = 0
        while pos < n:
            c = cleaned[pos]
            if c == "`":
                pos += 1
                while pos < n and cleaned[pos] != "`":
                    pos += 1
                pos += 1
                continue
            if c == '"' or c == "'":
                quote = c
                pos += 1
                while pos < n:
                    if cleaned[pos] == "\\":
                        pos += 2
                        continue
                    if cleaned[pos] == quote:
                        pos += 1
                        break
                    pos += 1
                continue
            if c == "{":
                brace_depth += 1
            elif c == "}":
                brace_depth -= 1
                if brace_depth == 0:
                    bodies[fn_name] = cleaned[body_start : pos + 1]
                    break
            pos += 1
    return bodies


def verify_go_test_selectors_in_overlays(
    overlay_paths: Iterable[pathlib.Path],
    selectors: Iterable[str],
) -> list[str]:
    """Verify each selector's parent func exists and any child t.Run is scoped inside that parent."""
    bodies: dict[str, str] = {}
    for p in overlay_paths:
        if not p.is_file():
            return [f"overlay file missing: {p}"]
        bodies.update(_extract_go_test_bodies(p.read_text(encoding="utf-8")))

    violations: list[str] = []
    for selector in selectors:
        parent, child = normalize_go_selector(selector)
        body = bodies.get(parent)
        if body is None:
            violations.append(f"missing Go test function {parent}")
            continue
        if child is not None:
            # Check each nested subtest segment appears as a t.Run("<seg>", ...) inside parent's body.
            found_runs = set(_TRUN_LITERAL_RE.findall(body))
            for seg in child.split("/"):
                if seg not in found_runs:
                    violations.append(f'missing t.Run("{seg}", ...) inside {parent}')
    return violations
