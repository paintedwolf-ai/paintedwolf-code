"""Go build and concurrency options shared by admission, compilation and test execution."""

from dataclasses import dataclass
import shlex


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
    fixed = any(name in {"-race", "-cpu", "-test.cpu", "-p", "-parallel", "-test.parallel"}
                for name, _ in options)
    # Go applies GOFLAGS first, then command-line options. A bare boolean
    # enables the flag without consuming the following argument.
    race = False
    for name, group in options:
        if name == "-race":
            race = group[0].partition("=")[2] not in {"0", "f", "F", "false", "False", "FALSE"}
    defaults = tuple(token for name, group in inherited if name != "-p" for token in group)
    # Keep unchanged packages cacheable across snapshots with different absolute paths.
    if not any(name == "-trimpath" for name, _ in inherited):
        defaults = ("-trimpath", *defaults)
    return GoFlags(fixed, defaults, race)


def without_trimpath(environment):
    """Return a copy of environment with GOFLAGS preserving every option except -trimpath."""
    env = dict(environment)
    raw = env.get("GOFLAGS")
    if raw is None:
        return env
    kept = [
        token
        for name, group in _options(shlex.split(raw))
        if name != "-trimpath"
        for token in group
    ]
    # Keep GOFLAGS non-empty when trimming leaves no other flags so a persistent
    # GOENV GOFLAGS=-trimpath default is not reactivated.
    env["GOFLAGS"] = shlex.join(kept) if kept else "-trimpath=false"
    return env
