"""Command validation, width bounding, and attribution for the shared `thinmint` profile."""

from functools import lru_cache
import os
from pathlib import Path
import re
import shlex
import subprocess

from verification_lifecycle.go_flags import go_flags
from verification_resources import bounded_environment, lock_source

THINMINT_PROFILE = "thinmint"
THINMINT_EXCLUSIVE_PROFILE = "thinmint-exclusive"
EXCLUSIVE_EXAMPLE = (
    'python3 "$SCHED/scripts/test-execution.py" run --name thinmint-exclusive --label <CARD> -- <command>'
)
SCAN_MAX_WORKERS = 6
LABEL_PATTERN = re.compile(r"[A-Za-z0-9._-]{1,80}")

GO_SUBCOMMANDS = frozenset({"build", "vet", "test"})
GO_WIDTH_FLAGS = frozenset({"-p", "-parallel", "-cpu", "-test.parallel", "-test.cpu"})
GO_DISALLOWED_FLAGS = GO_WIDTH_FLAGS | frozenset({
    "-exec", "-toolexec", "-vettool",
    "-race",
    "-bench", "-test.bench",
    "-fuzz", "-test.fuzz",
    "-cpuprofile", "-test.cpuprofile",
    "-memprofile", "-test.memprofile",
    "-blockprofile", "-test.blockprofile",
    "-mutexprofile", "-test.mutexprofile",
    "-trace", "-test.trace",
    "-coverprofile", "-test.coverprofile",
    "-outputdir", "-test.outputdir",
})
GO_VALUE_FLAGS = frozenset({
    "-run", "-test.run", "-skip", "-test.skip",
    "-tags", "-ldflags", "-gcflags", "-asmflags", "-gccgoflags",
    "-mod", "-modfile", "-overlay", "-timeout", "-test.timeout",
    "-list", "-test.list", "-count", "-test.count", "-shuffle", "-test.shuffle",
    "-buildmode", "-compiler", "-installsuffix", "-pkgdir", "-o", "-C",
    "-covermode", "-coverpkg", "-pgo", "-debug-actiongraph",
    "-debug-trace",
})


def reject(reason):
    raise ValueError(
        f"thinmint shared profile rejects {reason}. "
        f"Use exclusive admission instead: {EXCLUSIVE_EXAMPLE}"
    )


def validate_label(label):
    """Validate an attribution label (1..80 ASCII letters, digits, dots, underscores, hyphens)."""
    if not isinstance(label, str) or not LABEL_PATTERN.fullmatch(label):
        raise ValueError(
            "invalid --label: must be 1 to 80 ASCII letters, digits, dots, underscores, or hyphens"
        )
    return label


@lru_cache(maxsize=1)
def scheduler_revision():
    """Return the submitting scheduler checkout's git HEAD SHA once per process, or 'unknown'."""
    repo_root = Path(__file__).resolve().parents[2]
    try:
        output = subprocess.check_output(
            ["git", "--no-optional-locks", "-C", str(repo_root), "rev-parse", "HEAD"],
            stderr=subprocess.DEVNULL,
            text=True,
            timeout=10,
        ).strip()
        return output if output else "unknown"
    except (OSError, subprocess.SubprocessError, ValueError):
        return "unknown"


def _normalize_flag(token):
    name, separator, value = token.partition("=")
    if name.startswith("--"):
        name = name[1:]
    return name, separator, value


def _check_go_tokens(tokens, source, *, in_test_args=False):
    packages = []
    index = 0
    while index < len(tokens):
        token = tokens[index]
        if not in_test_args and token in {"-args", "--args", "--"}:
            _check_go_tokens(tokens[index + 1:], source, in_test_args=True)
            break
        if not token.startswith("-") or token == "-":
            if not in_test_args:
                packages.append(token)
            index += 1
            continue
        name, separator, _ = _normalize_flag(token)
        if name in GO_WIDTH_FLAGS:
            reject(f"width override {name} in {source}")
        if name in GO_DISALLOWED_FLAGS:
            reject(f"flag {name} in {source}")
        if not separator and name in GO_VALUE_FLAGS:
            index += 2
        else:
            index += 1
    return packages


def _is_single_explicit_package(packages):
    if len(packages) != 1:
        return False
    pkg = packages[0]
    if pkg in {"all", "std", "cmd"} or pkg.endswith(".go") or "..." in pkg:
        return False
    return True


def _strip_parent_p_flag(tokens):
    """Drop only the parent scheduler's `-p`/`-p=N` bound from inherited GOFLAGS."""
    result = []
    index = 0
    while index < len(tokens):
        token = tokens[index]
        name, separator, _ = _normalize_flag(token)
        if name == "-p":
            index += 1 if separator else 2
            continue
        result.append(token)
        index += 1
    return result


def _validate_go(command, environment, *, inherited=False):
    if len(command) < 2 or command[1] not in GO_SUBCOMMANDS:
        sub = command[1] if len(command) >= 2 else "(missing subcommand)"
        reject(f"go subcommand {sub!r}")
    subcommand = command[1]
    raw_goflags = environment.get("GOFLAGS", "")
    if raw_goflags:
        try:
            inherited_tokens = shlex.split(raw_goflags)
        except ValueError:
            reject("unparseable GOFLAGS")
        tokens_to_check = _strip_parent_p_flag(inherited_tokens) if inherited else inherited_tokens
        _check_go_tokens(tokens_to_check, "GOFLAGS")
        # Re-check with shared flag parser for completeness.
        parsed_flags = go_flags(environment, ())
        if parsed_flags.race:
            reject("race flag in GOFLAGS")
    packages = _check_go_tokens(command[2:], "arguments")
    single_package = subcommand == "test" and _is_single_explicit_package(packages)
    return {
        "kind": "go",
        "subcommand": subcommand,
        "packages": packages,
        "single_package": single_package,
    }


def _validate_scan(command):
    if len(command) < 2 or command[1] != "scan":
        sub = command[1] if len(command) >= 2 else "(missing subcommand)"
        reject(f"thinmint subcommand {sub!r}")
    scan_workers = None
    seen_workers = False
    index = 2
    while index < len(command):
        token = command[index]
        if token == "scan":
            reject("multiple scan invocations in one command")
        name, separator, value = _normalize_flag(token)
        if name == "-workers":
            if seen_workers:
                reject("duplicate --workers flag")
            seen_workers = True
            if not separator:
                index += 1
                if index >= len(command):
                    reject("missing value for --workers")
                value = command[index]
            if not re.fullmatch(r"\d+", value):
                reject(f"non-integer --workers value {value!r}")
            parsed = int(value)
            if not 0 <= parsed <= SCAN_MAX_WORKERS:
                reject(f"--workers value {parsed} outside 0..{SCAN_MAX_WORKERS}")
            scan_workers = parsed
        index += 1
    return {
        "kind": "thinmint_scan",
        "scan_workers": scan_workers,
    }


def validate_command(command, environment, *, inherited=False):
    """Validate that `command` belongs to a supported shared ThinMint family before taking a lease."""
    if not command:
        reject("empty command")
    executable = os.path.basename(command[0])
    if executable == "go":
        return _validate_go(command, environment, inherited=inherited)
    if executable == "thinmint":
        return _validate_scan(command)
    reject(f"command {executable!r}")


def admission_ceiling(plan, requested):
    """Apply command-family admission caps before queuing."""
    if plan["kind"] == "thinmint_scan":
        cap = min(requested, SCAN_MAX_WORKERS)
        scan_workers = plan.get("scan_workers")
        if scan_workers is not None and scan_workers > 0:
            cap = min(cap, scan_workers)
        return max(1, cap)
    return requested


def _rewrite_scan_workers(command, workers):
    result = [command[0], command[1]]
    replaced = False
    index = 2
    while index < len(command):
        token = command[index]
        name, separator, _ = _normalize_flag(token)
        if name == "-workers":
            if not separator:
                index += 1
            result.append(f"--workers={workers}")
            replaced = True
        else:
            result.append(token)
        index += 1
    if not replaced:
        result.insert(2, f"--workers={workers}")
    return result


def prepare_execution(plan, command, environment, grant):
    """Return `(env, argv)` bounded by the admitted worker grant `W`."""
    if plan["kind"] == "thinmint_scan":
        user_gomaxprocs = int(environment.get("GOMAXPROCS", grant))
        if user_gomaxprocs < 1:
            raise ValueError("GOMAXPROCS must be positive")
        effective_gomaxprocs = min(grant, user_gomaxprocs)
        user_scan = plan.get("scan_workers")
        if user_scan is None or user_scan == 0:
            effective_workers = effective_gomaxprocs
        else:
            effective_workers = min(grant, effective_gomaxprocs, user_scan)
        env = bounded_environment({**environment, "GOMAXPROCS": str(effective_gomaxprocs)}, grant)
        env["GOMAXPROCS"] = str(effective_gomaxprocs)
        return env, _rewrite_scan_workers(command, effective_workers)

    base = dict(environment)
    if plan["single_package"]:
        user_gomaxprocs = int(base.get("GOMAXPROCS", grant))
        user_parallel = int(base.get("GO_TEST_PARALLEL", grant))
        if user_gomaxprocs < 1 or user_parallel < 1:
            raise ValueError("GOMAXPROCS and GO_TEST_PARALLEL must be positive")
        base["GO_TEST_P"] = "1"
        base["GOMAXPROCS"] = str(min(grant, user_gomaxprocs))
        base["GO_TEST_PARALLEL"] = str(min(grant, user_parallel))
    env = bounded_environment(base, grant)
    argv = list(command)
    if plan["subcommand"] == "test":
        argv.insert(2, f"-parallel={env['GO_TEST_PARALLEL']}")
    return env, argv
