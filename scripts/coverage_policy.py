"""Coverage floors from scripts/coverage-policy.json, compared without rounding.

`coverage_policy.py get go.total` prints a floor; `coverage_policy.py 62.4`
validates a percentage; `coverage_policy.py 62.4 62` exits 1 below the floor.
"""

from decimal import Decimal, InvalidOperation
from fnmatch import fnmatchcase
from functools import cache
import json
from pathlib import Path, PurePosixPath
import re
import sys

POLICY = Path(__file__).resolve().parent / "coverage-policy.json"
REPO_ROOT = Path(__file__).resolve().parents[1]
DEFAULT_GO_DIR = REPO_ROOT / "lycaon"
EXEMPT_SEGMENT = re.compile(r"^[A-Za-z0-9_.-]+$")


@cache
def test_code_rule():
    path = Path(__file__).resolve().parents[1] / "lycaon/test/contract/maintainability/test-code.json"
    return json.loads(path.read_text())


def is_test_code(path):
    rule = test_code_rule()
    return (any(part in rule["directories"] for part in path.parts[:-1])
            or any(fnmatchcase(path.name, glob) for glob in rule["names"]))


def percentage(value):
    try:
        number = Decimal(str(value))
    except InvalidOperation as error:
        raise ValueError("coverage percentages must be numbers between 0 and 100") from error
    if not number.is_finite() or not 0 <= number <= 100:
        raise ValueError("coverage percentages must be numbers between 0 and 100")
    return number


def policy():
    return json.loads(POLICY.read_text())


def get(key):
    """One floor by dotted key, such as go.changed.percent."""
    value = policy()
    for part in key.split("."):
        if not isinstance(value, dict) or part not in value:
            raise ValueError(f"no coverage policy value {key}")
        value = value[part]
    if isinstance(value, dict) or isinstance(value, bool):
        raise ValueError(f"coverage policy value {key} is not a number")
    return value


def changed(language):
    """The changed-statement floor: a percentage and a grace count of statements."""
    floor = {"percent": percentage(get(f"{language}.changed.percent")), "grace": get(f"{language}.changed.grace")}
    if type(floor["grace"]) is not int or floor["grace"] < 0:
        raise ValueError(f"{language}.changed.grace must be a nonnegative integer")
    return floor


def python_suites():
    """The Python suites that measure scripts: a discovery start directory, a file pattern, and optionally a
    requirements file, an entry point that replaces discovery, and the verification plan's change areas whose
    paths alone select the suite when no changed source is measured."""
    value = policy().get("python", {}).get("suites")
    if not isinstance(value, dict) or not value:
        raise ValueError("python.suites must declare at least one suite")
    for name, suite in value.items():
        if (not isinstance(suite, dict)
                or not {"start", "pattern"} <= set(suite) <= {"start", "pattern", "requirements", "entry", "areas"}
                or not all(isinstance(item, str) and item for key, item in suite.items() if key != "areas")
                or not isinstance(suite.get("areas", []), list)
                or not all(isinstance(item, str) and item for item in suite.get("areas", []))):
            raise ValueError(f"python suite {name} needs a start directory, a pattern, and optionally a requirements "
                             "file, an entry point and selecting change areas")
    return value


def portable_python_witnesses():
    """The Go test binaries that witness Portable Python statements natively: the packages each runs, the tests it
    selects, whether it needs the staged image or the Git engine, and the target packages without which it is
    not run."""
    value = policy().get("go", {}).get("portable_python_witnesses")
    if not isinstance(value, dict) or not value:
        raise ValueError("go.portable_python_witnesses must declare at least one witness")
    for name, witness in value.items():
        if (not isinstance(witness, dict)
                or not {"binaries", "tests"} <= set(witness) <= {"binaries", "tests", "image", "git", "when_targets"}
                or not isinstance(witness["tests"], str) or not witness["tests"]
                or not all(isinstance(witness.get(key, []), list) and all(isinstance(item, str) and item
                                                                          for item in witness.get(key, []))
                           for key in ("binaries", "when_targets"))
                or not witness["binaries"]
                or not all(witness.get(key, True) is True for key in ("image", "git"))):
            raise ValueError(f"portable Python witness {name} needs binaries, a test selection, and optional "
                             "image, git and when_targets")
    return value


def _module_path(go_dir):
    for line in (Path(go_dir) / "go.mod").read_text(encoding="utf-8").splitlines():
        parts = line.split()
        if len(parts) >= 2 and parts[0] == "module":
            return parts[1]
    raise ValueError(f"could not determine module path from {Path(go_dir) / 'go.mod'}")


def _dir_has_production_go(directory):
    return directory.is_dir() and any(
        child.is_file() and child.name.endswith(".go") and not child.name.endswith("_test.go")
        for child in directory.iterdir()
    )


def exempt_packages(go_dir=None, module=None, *, exempt_file=None, packages=None, excluded_tiers=None):
    """Validate and return exact full Go package import paths listed in coverage-exempt.txt."""
    go_root = Path(go_dir) if go_dir is not None else DEFAULT_GO_DIR
    mod = module or _module_path(go_root)
    source = Path(exempt_file) if exempt_file is not None else go_root / "coverage-exempt.txt"
    if not source.is_file():
        return frozenset()
    if excluded_tiers is None:
        plan_path = REPO_ROOT / "scripts" / "verification-plan.json"
        if plan_path.is_file():
            excluded_tiers = re.compile(json.loads(plan_path.read_text(encoding="utf-8"))["go"]["test:short"]["exclude"])
    seen = set()
    resolved = []
    for raw in source.read_text(encoding="utf-8").splitlines():
        entry = raw.split("#", 1)[0].strip()
        if not entry:
            continue
        if any(ch.isspace() for ch in entry):
            raise ValueError(f"invalid coverage exemption {entry!r}: contains whitespace")
        if entry.startswith("/") or entry.endswith("/") or entry.startswith(mod + "/") or entry == mod:
            raise ValueError(f"invalid coverage exemption {entry!r}: expected module-relative Go package path")
        parts = PurePosixPath(entry).parts
        if not parts or any(part in (".", "..", "...") or not EXEMPT_SEGMENT.match(part) for part in parts):
            raise ValueError(f"invalid coverage exemption {entry!r}: malformed package path")
        if entry in seen:
            raise ValueError(f"duplicate coverage exemption {entry!r}")
        seen.add(entry)
        full_path = f"{mod}/{entry}"
        if excluded_tiers is not None and excluded_tiers.search(full_path):
            raise ValueError(f"stale coverage exemption {entry!r}: outside measured Go package scope")
        if packages is not None:
            info = packages.get(full_path)
            if info is None:
                # Account for platform-specific packages omitted from the current host's go list.
                if not _dir_has_production_go(go_root / entry):
                    raise ValueError(f"stale coverage exemption {entry!r}: not a measured Go package")
            elif not info.get("has_go_sources", True):
                raise ValueError(f"stale coverage exemption {entry!r}: package has no non-test Go sources")
        elif not _dir_has_production_go(go_root / entry):
            raise ValueError(f"stale coverage exemption {entry!r}: not a measured Go package")
        resolved.append(full_path)
    return frozenset(resolved)


def read_go_coverprofile(path):
    """Read a Go coverprofile strictly: reject malformed/incomplete rows and non-normalized paths."""
    blocks = {}
    with Path(path).open(encoding="utf-8") as stream:
        if not next(stream, "").startswith("mode:"):
            raise ValueError("coverage profile is missing its mode header")
        for lineno, raw in enumerate(stream, start=2):
            line = raw.strip()
            if not line:
                continue
            parts = line.split()
            if len(parts) != 3:
                raise ValueError(f"incomplete coverage profile row at line {lineno}: {line!r}")
            loc, stmts_raw, count_raw = parts
            if ":" not in loc:
                raise ValueError(f"malformed coverage location at line {lineno}: {loc!r}")
            file_part, span_part = loc.rsplit(":", 1)
            if (not file_part or "\\" in file_part or file_part.startswith("/") or file_part.endswith("/")
                    or "//" in file_part or any(seg in ("", ".", "..") for seg in file_part.split("/"))):
                raise ValueError(f"non-normalized coverage path at line {lineno}: {file_part!r}")
            if not re.fullmatch(r"\d+\.\d+,\d+\.\d+", span_part):
                raise ValueError(f"malformed coverage span at line {lineno}: {span_part!r}")
            try:
                stmts = int(stmts_raw)
                count = int(count_raw)
            except ValueError as exc:
                raise ValueError(f"non-integer statement/count at line {lineno}: {line!r}") from exc
            if stmts < 0 or count < 0:
                raise ValueError(f"negative statement/count at line {lineno}: {line!r}")
            key = (loc, stmts)
            blocks[key] = blocks.get(key, 0) + count
    if not blocks:
        raise ValueError("coverage profile contains no statement rows")
    return blocks


def profile_total_percentage(path) -> str:
    """Return exact statement coverage percentage string for a complete Go coverprofile."""
    blocks = read_go_coverprofile(path)
    total_stmts = sum(stmts for _, stmts in blocks)
    if total_stmts <= 0:
        raise ValueError("coverage profile has zero total statements")
    covered_stmts = sum(stmts for (_, stmts), count in blocks.items() if count > 0)
    pct = (Decimal(covered_stmts) * Decimal(100)) / Decimal(total_stmts)
    one_decimal = pct.quantize(Decimal("0.1"))
    return f"{one_decimal:.1f}" if pct == one_decimal else format(pct.normalize(), "f")


def profile_package_percentages(path) -> list[tuple[str, str]]:
    """Return sorted (package, pct_str) pairs for a complete Go coverprofile."""
    blocks = read_go_coverprofile(path)
    pkg_totals: dict[str, int] = {}
    pkg_covered: dict[str, int] = {}
    for (loc, stmts), count in blocks.items():
        file_part = loc.rsplit(":", 1)[0]
        if "/" not in file_part:
            raise ValueError(f"coverage path has no package directory: {file_part!r}")
        pkg = file_part.rsplit("/", 1)[0]
        pkg_totals[pkg] = pkg_totals.get(pkg, 0) + stmts
        if count > 0:
            pkg_covered[pkg] = pkg_covered.get(pkg, 0) + stmts
    rows = []
    for pkg in sorted(pkg_totals):
        total = pkg_totals[pkg]
        if total <= 0:
            continue
        pct = (Decimal(pkg_covered.get(pkg, 0)) * Decimal(100)) / Decimal(total)
        rows.append((pkg, format(pct, ".17g")))
    return rows


def main(arguments):
    try:
        if arguments and arguments[0] == "profile-total" and len(arguments) == 2:
            print(profile_total_percentage(arguments[1]))
            return 0
        if arguments and arguments[0] == "profile-packages" and len(arguments) == 2:
            for pkg, pct in profile_package_percentages(arguments[1]):
                print(f"{pkg} {pct}")
            return 0
        if arguments and arguments[0] == "exempt-packages":
            go_dir = None
            module = None
            exempt_file = None
            idx = 1
            while idx < len(arguments):
                flag = arguments[idx]
                if flag in ("--go-dir", "--module", "--exempt-file") and idx + 1 < len(arguments):
                    if flag == "--go-dir":
                        go_dir = arguments[idx + 1]
                    elif flag == "--module":
                        module = arguments[idx + 1]
                    else:
                        exempt_file = arguments[idx + 1]
                    idx += 2
                else:
                    raise ValueError(f"unexpected argument for exempt-packages: {flag}")
            for pkg in sorted(exempt_packages(go_dir, module, exempt_file=exempt_file)):
                print(pkg)
            return 0
        if len(arguments) == 2 and arguments[0] == "get":
            print(get(arguments[1]))
            return 0
        if len(arguments) not in (1, 2):
            raise ValueError("expected `get <key>`, `exempt-packages`, or a percentage and an optional minimum")
        actual = percentage(arguments[0])
        if len(arguments) == 1:
            print(actual)
            return 0
        return 0 if actual >= percentage(arguments[1]) else 1
    except ValueError as error:
        print(f"coverage: {error}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
