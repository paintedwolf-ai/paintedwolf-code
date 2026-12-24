"""Go build and concurrency options shared by admission, compilation and test execution."""

from dataclasses import dataclass
import hashlib
import os
from pathlib import Path
import shlex
import sys

CGO_ANALYSIS_DIR_DEFINE = "-DPW_GO_ANALYSIS_DIR="
DEFAULT_CGO_CFLAGS = ("-g", "-O2")
# Every go test and build flag that takes a value, which Go also accepts as the next argument.
TEST_VALUE_FLAGS = ("bench", "benchtime", "blockprofile", "blockprofilerate", "count", "coverprofile", "cpu", "cpuprofile",
                    "fuzz", "fuzzminimizetime", "fuzztime", "list", "memprofile", "memprofilerate", "mutexprofile",
                    "mutexprofilefraction", "outputdir", "parallel", "run", "shuffle", "skip", "timeout", "trace")
BUILD_VALUE_FLAGS = ("C", "asmflags", "buildmode", "compiler", "covermode", "coverpkg", "exec", "gccgoflags", "gcflags",
                     "installsuffix", "ldflags", "mod", "modfile", "o", "overlay", "p", "pgo", "pkgdir", "tags",
                     "toolexec", "vet")
VALUE_FLAGS = frozenset([*(f"-{name}" for name in (*TEST_VALUE_FLAGS, *BUILD_VALUE_FLAGS)),
                         *(f"-test.{name}" for name in TEST_VALUE_FLAGS)])


@dataclass(frozen=True)
class GoFlags:
    fixed_width: bool
    without_p: tuple
    race: bool


def _options(tokens):
    """Keep each option with its operand so a pattern cannot become a worker flag."""
    parts = iter(tokens)
    for token in parts:
        name, separator, _ = token.partition("=")
        if name.startswith("--"):
            name = name[1:]
        if not separator and name in VALUE_FLAGS:
            value = next(parts, None)
            yield name, (token,) if value is None else (token, value)
        else:
            yield name, (token,)


def package_patterns(arguments):
    """The packages of a go test command line and the build tags that select their files."""
    patterns, tags = [], []
    for name, group in _options(arguments):
        if name == "-args":
            break
        if name == "-tags":
            tags = list(group)
        elif not name.startswith("-"):
            patterns.extend(group)
    return patterns, tags


def go_flags(environment, flags=()):
    """Inspect limits and compose the inherited defaults before applying the package grant."""
    inherited = list(_options(shlex.split(environment.get("GOFLAGS", ""))))
    options = [*inherited, *_options(flags)]
    fixed = any(name in {"-race", "-cpu", "-test.cpu", "-p", "-parallel", "-test.parallel"}
                for name, _ in options)
    # Go applies GOFLAGS first, then command-line options. A bare boolean
    # enables the flag without consuming the following argument.
    race = False
    for name, group in options:
        if name == "-args":
            break
        if name == "-race":
            race = group[0].partition("=")[2] not in {"0", "f", "F", "false", "False", "FALSE"}
    defaults = tuple(token for name, group in inherited if name != "-p" for token in group)
    # Keep unchanged packages cacheable across snapshots with different absolute paths.
    if not any(name == "-trimpath" for name, _ in inherited):
        defaults = ("-trimpath", *defaults)
    return GoFlags(fixed, defaults, race)


def cgo_analysis_cflags(environment, directory):
    """Key cgo GOCACHE entries to the analyzed directory without disabling -trimpath.

    Under -trimpath, cmd/go omits the package directory from the build-cache
    action ID, yet cmd/cgo still emits absolute //line directives in generated
    .cgo1.go files. Scoping CGO_CFLAGS to the resolved directory isolates only
    cgo packages so static analyzers never read //line paths from another
    checkout or deleted snapshot slot.
    """
    existing = environment.get("CGO_CFLAGS", "").strip()
    tokens = shlex.split(existing) if existing else list(DEFAULT_CGO_CFLAGS)
    kept = [token for token in tokens if not token.startswith(CGO_ANALYSIS_DIR_DEFINE)]
    digest = hashlib.sha256(str(Path(directory).resolve()).encode("utf-8")).hexdigest()[:12]
    return shlex.join([*kept, f"{CGO_ANALYSIS_DIR_DEFINE}{digest}"])


def cgo_analysis_environment(environment, directory):
    """Return an environment whose cgo GOCACHE entries belong to directory."""
    env = dict(environment)
    env["CGO_CFLAGS"] = cgo_analysis_cflags(environment, directory)
    return env


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "cgo-cflags":
        sys.stdout.write(cgo_analysis_cflags(os.environ, sys.argv[2]) + "\n")
    else:
        raise SystemExit("usage: go_flags.py cgo-cflags <directory>")
