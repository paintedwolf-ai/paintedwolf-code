"""Run Go analysis over an explicit scope."""
import argparse
from pathlib import Path
import subprocess
import sys

from verification_plan import go_selection, validate_selection

ROOT = Path(__file__).resolve().parents[2]


def commands(mode, binary, arguments):
    parser = argparse.ArgumentParser(add_help=False, allow_abbrev=False)
    parser.add_argument('--scope', action='append')
    options, flags = parser.parse_known_args(arguments)
    packages = options.scope or ['./...']
    if not go_selection(packages, 'Go lint')['shareable']:
        raise ValueError('Go lint scopes must name relative package directories within lycaon/')
    validate_selection(['test:digest'], packages)
    if mode not in {'fast', 'full'}:
        raise ValueError('Go lint mode must be fast or full')
    # Fast-only analysis leaves govet out, so fast mode runs it on its own
    # through the same configuration, which keeps its nolint directives.
    if mode == 'fast':
        return [[binary, 'run', '--enable-only', 'govet', *flags, *packages],
                [binary, 'run', '--fast-only', *flags, *packages]]
    return [[binary, 'run', *flags, *packages]]


def main(arguments):
    mode, binary, *extra = arguments
    for command in commands(mode, binary, extra):
        result = subprocess.call(command, cwd=ROOT / 'lycaon')
        if result:
            return result
    return 0


if __name__ == '__main__':
    try:
        raise SystemExit(main(sys.argv[1:]))
    except ValueError as error:
        print(str(error), file=sys.stderr)
        raise SystemExit(2)
