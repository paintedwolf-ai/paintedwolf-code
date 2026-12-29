"""Go build and concurrency options shared by admission, compilation and test execution."""

from dataclasses import dataclass
import hashlib
import os
from pathlib import Path
import shlex
import sys

CGO_ANALYSIS_DIR_DEFINE = "-DPW_GO_ANALYSIS_DIR="
DEFAULT_CGO_CFLAGS = ("-g", "-O2")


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
        if not separator and name in {"-p", "-cpu", "-test.cpu", "-parallel", "-test.parallel",
                                     "-run", "-test.run", "-skip", "-test.skip", "-bench", "-test.bench",
                                     "-tags", "-ldflags", "-gcflags", "-asmflags"}:
            value = next(parts, None)
            yield name, (token,) if value is None else (token, value)
        else:
            yield name, (token,)


def go_flags(environment, flags=()):
    """Inspect limits and compose the inherited defaults before applying the package grant."""
    inherited = list(_options(shlex.split(environment.get("GOFLAGS", ""))))
    options = [*inherited, *_options(flags)]
    # Go applies GOFLAGS first, then command-line options up to -args. A bare
    # boolean enables the flag without consuming the following argument.
    go_options = []
    for item in options:
        if item[0] == "-args":
            break
        go_options.append(item)
    fixed = any(name in {"-race", "-cpu", "-test.cpu", "-p", "-parallel", "-test.parallel"}
                for name, _ in go_options)
    race = False
    for name, group in go_options:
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
