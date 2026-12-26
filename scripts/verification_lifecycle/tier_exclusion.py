"""Detect Go test files excluded by build-tag tiers and format their summary notice."""

from pathlib import Path
import re

from verification_plan import flag_tags

BUILD_CONSTRAINT = re.compile(r"^//go:build\s+(.+)$")
IDENTIFIER = re.compile(r"[A-Za-z_][A-Za-z0-9_.]*")


def tier_tags(data):
    """Tags some declared Go target enables; each gates a test tier."""
    tiers = {}
    for name, recipe in data["go"].items():
        for tag in flag_tags(recipe["options"], recipe.get("flags", [])):
            tiers.setdefault(tag, []).append(name)
    return tiers


def constraint_tags(path):
    """Identifiers in a file's //go:build line, read from the header before the package clause."""
    try:
        with open(path, encoding="utf-8", errors="replace") as stream:
            for line in stream:
                match = BUILD_CONSTRAINT.match(line.strip())
                if match:
                    return set(IDENTIFIER.findall(match.group(1)))
                if line.startswith("package "):
                    break
    except OSError:
        pass
    return set()


def excluded_tier_tests(records, tiers, enabled):
    """Per package, the test files a tier tag keeps out of a stage that does not enable it."""
    out = {}
    for record in records:
        files, tags = [], set()
        for name in record.get("IgnoredGoFiles") or []:
            if not name.endswith("_test.go"):
                continue
            missing = (constraint_tags(Path(record.get("Dir", "")) / name) & set(tiers)) - enabled
            if missing:
                files.append(name)
                tags |= missing
        if files:
            out[record["ImportPath"]] = {"tags": sorted(tags), "files": sorted(files)}
    return out


def exclusion_notice(name, excluded, tiers):
    """One line naming the tier tests a stage left out and the targets that run them."""
    files = sum(len(entry["files"]) for entry in excluded.values())
    tags = sorted({tag for entry in excluded.values() for tag in entry["tags"]})
    targets = sorted({target for tag in tags for target in tiers.get(tag, [])})
    return (f"test execution: {name}: {files} test files in {len(excluded)} packages need build tags "
            f"{', '.join(tags)} and did not run; {', '.join(targets)} run them")
