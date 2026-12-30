"""Identify Go test files excluded by tier tags and the targets that run them."""

from pathlib import Path
import re

from verification_plan import flag_tags, module_path


def tier_tags(data):
    """Tags some declared Go target enables; each gates a test tier."""
    tiers = {}
    for name, recipe in data["go"].items():
        for tag in flag_tags(recipe["options"], recipe.get("flags", [])):
            tiers.setdefault(tag, []).append(name)
    return tiers


BUILD_CONSTRAINT = re.compile(r"^//go:build\s+(.+)$")
IDENTIFIER = re.compile(r"[A-Za-z_][A-Za-z0-9_.]*")
NEGATED_TAG = re.compile(r"!\s*[A-Za-z_][A-Za-z0-9_.]*")
BUILD_TOKEN = re.compile(r"\s*(\|\||&&|[()!]|[A-Za-z_][A-Za-z0-9_.]*)")
STANDARD_BUILD_TAGS = frozenset({
    "aix", "android", "darwin", "dragonfly", "freebsd", "hurd", "illumos", "ios",
    "js", "linux", "netbsd", "openbsd", "plan9", "solaris", "unix", "wasip1", "windows",
    "386", "amd64", "arm", "arm64", "loong64", "mips", "mips64", "mips64le", "mipsle",
    "ppc64", "ppc64le", "riscv64", "s390x", "sparc64", "wasm",
    "cgo", "race", "msan", "asan", "purego", "netgo", "osusergo", "timetzdata",
})


def _is_platform_tag(tag):
    return tag in STANDARD_BUILD_TAGS or tag.startswith("go1.")


def build_constraint(path):
    """Raw //go:build expression from a file header before the package clause, or empty string."""
    try:
        with open(path, encoding="utf-8", errors="replace") as stream:
            for line in stream:
                match = BUILD_CONSTRAINT.match(line.strip())
                if match:
                    return match.group(1).strip()
                if line.startswith("package "):
                    break
    except OSError:
        pass
    return ""


def _non_platform_identifiers(expr):
    cleaned = NEGATED_TAG.sub(" ", expr)
    return {tag for tag in IDENTIFIER.findall(cleaned) if not _is_platform_tag(tag)}


def constraint_tags(path):
    """Positive non-platform identifiers in a file's //go:build line, read before the package clause."""
    expr = build_constraint(path)
    return _non_platform_identifiers(expr) if expr else set()


def _eval_build_expr(expr, enabled):
    """Evaluate a Go //go:build expression against enabled tags, treating platform tags as satisfied."""
    tokens = BUILD_TOKEN.findall(expr)
    pos = 0

    def parse_or():
        nonlocal pos
        val = parse_and()
        while pos < len(tokens) and tokens[pos] == "||":
            pos += 1
            right = parse_and()
            val = val or right
        return val

    def parse_and():
        nonlocal pos
        val = parse_unary()
        while pos < len(tokens) and tokens[pos] == "&&":
            pos += 1
            right = parse_unary()
            val = val and right
        return val

    def parse_unary():
        nonlocal pos
        if pos < len(tokens) and tokens[pos] == "!":
            pos += 1
            if pos < len(tokens) and tokens[pos] not in ("(", ")", "!", "&&", "||") and _is_platform_tag(tokens[pos]):
                pos += 1
                return True
            return not parse_unary()
        if pos < len(tokens) and tokens[pos] == "(":
            pos += 1
            val = parse_or()
            if pos < len(tokens) and tokens[pos] == ")":
                pos += 1
            return val
        if pos < len(tokens):
            tag = tokens[pos]
            pos += 1
            if _is_platform_tag(tag):
                return True
            return tag in enabled
        return True

    return parse_or() if tokens else True


def _package_matches_recipe(package, recipe, module_prefix):
    exclude = recipe.get("exclude", "")
    if exclude and re.search(exclude, package):
        return False
    if module_prefix and (package == module_prefix or package.startswith(module_prefix + "/")):
        rel = "." if package == module_prefix else "./" + package[len(module_prefix) + 1:]
    else:
        rel = package
    for pattern in recipe.get("packages", []):
        if pattern == "./...":
            return True
        if pattern.endswith("/..."):
            prefix = pattern[:-4]
            if rel == prefix or rel.startswith(prefix + "/"):
                return True
        elif rel == pattern:
            return True
    return False


def excluded_tier_tests(records, tiers, enabled):
    """Per package, the test files a tier tag keeps out of a stage that does not enable it."""
    out = {}
    for record in records:
        files, tags, constraints = [], set(), {}
        for name in record.get("IgnoredGoFiles") or []:
            if not name.endswith("_test.go"):
                continue
            expr = build_constraint(Path(record.get("Dir", "")) / name)
            if not expr:
                continue
            file_tags = _non_platform_identifiers(expr)
            if not (file_tags & set(tiers)):
                continue
            if _eval_build_expr(expr, enabled):
                continue
            files.append(name)
            tags |= (file_tags - enabled)
            constraints[name] = expr
        if files:
            out[record["ImportPath"]] = {"tags": sorted(tags), "files": sorted(files), "constraints": constraints}
    return out


def exclusion_notice(name, excluded, tiers, catalog=None):
    """One line naming the tier tests a stage left out and the targets that run them."""
    files = sum(len(entry["files"]) for entry in excluded.values())
    tags = sorted({tag for entry in excluded.values() for tag in entry["tags"]})
    if catalog is not None:
        try:
            mod_prefix = module_path()
        except (OSError, AttributeError):
            mod_prefix = ""
        go_targets = [
            (target_name, recipe, flag_tags(recipe.get("options", []), recipe.get("flags", [])))
            for target_name, recipe in sorted(catalog.get("go", {}).items())
        ]
    else:
        mod_prefix = ""
        all_targets = sorted({target for names in tiers.values() for target in names})
        tier_target_tags = {
            target: {tag for tag, names in tiers.items() if target in names}
            for target in all_targets
        }

    groups = {}
    for pkg, entry in sorted(excluded.items()):
        constraints = entry.get("constraints") or {}
        fallback_expr = " && ".join(entry["tags"])
        for filename in entry["files"]:
            expr = constraints.get(filename) or fallback_expr
            if catalog is not None:
                runners = tuple(
                    target_name
                    for target_name, recipe, target_tags in go_targets
                    if _eval_build_expr(expr, target_tags) and _package_matches_recipe(pkg, recipe, mod_prefix)
                )
            else:
                runners = tuple(
                    target_name
                    for target_name, target_tags in tier_target_tags.items()
                    if _eval_build_expr(expr, target_tags)
                )
            groups[runners] = groups.get(runners, 0) + 1

    if len(groups) == 1:
        (runners, _), = groups.items()
        runner_text = f"{', '.join(runners)} run them" if runners else "no target runs them"
    else:
        ordered = sorted(groups.items(), key=lambda item: (len(item[0]) == 0, item[0]))
        parts = [
            f"{', '.join(runners)} run {count}" if runners else f"no target runs {count}"
            for runners, count in ordered
        ]
        runner_text = "; ".join(parts)
    return (f"test execution: {name}: {files} test files in {len(excluded)} packages need build tags "
            f"{', '.join(tags)} and did not run; {runner_text}")
