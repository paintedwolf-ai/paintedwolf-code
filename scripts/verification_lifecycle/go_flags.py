"""Go concurrency options shared by admission, compilation and test execution."""

from dataclasses import dataclass
import shlex


@dataclass(frozen=True)
class GoFlags:
    fixed_width: bool
    without_p: tuple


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
    """Inspect inherited and stage options, retaining the inherited tokens except package concurrency."""
    inherited = list(_options(shlex.split(environment.get("GOFLAGS", ""))))
    names = {name for name, _ in inherited}
    names.update(name for name, _ in _options(flags))
    fixed = names.intersection({"-race", "-cpu", "-test.cpu", "-p", "-parallel", "-test.parallel"})
    return GoFlags(bool(fixed), tuple(token for name, group in inherited if name != "-p" for token in group))
