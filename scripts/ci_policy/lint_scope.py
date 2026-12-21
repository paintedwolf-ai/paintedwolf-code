"""Run Go analysis over an explicit scope."""
import argparse
import os
from pathlib import Path
import subprocess
import sys

from verification_lifecycle.go_flags import without_trimpath
from verification_plan import go_selection, validate_selection

ROOT = Path(__file__).resolve().parents[2]


def analysis_width(workers):
    """Bound the analyzer pool independently of the Go package loader."""
    # Full analysis peaked at 10,963 MiB with one worker and 11,672 with two.
    # Round both the initial cost and each additional worker up.
    spare_mib = workers * 2048 - 11 * 1024
    return min(workers, 1 + max(0, spare_mib) // 768)


def commands(mode, binary, arguments):
    parser = argparse.ArgumentParser(add_help=False, allow_abbrev=False)
    parser.add_argument('--scope', action='append')
    if mode == 'full':
        parser.add_argument('-j', '--concurrency', type=int)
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
    width = analysis_width(int(os.environ.get('PW_TEST_WORKERS', '1')))
    if options.concurrency:
        if options.concurrency < 0:
            raise ValueError('lint concurrency cannot be negative')
        width = min(width, options.concurrency)
    return [[binary, 'run', f'--concurrency={width}', *flags, *packages]]


def lint_environment(environment=None):
    """Keep all inherited Go options for lint except -trimpath so cgo //line paths stay local."""
    return without_trimpath(os.environ if environment is None else environment)


def main(arguments):
    mode, binary, *extra = arguments
    env = lint_environment()
    for command in commands(mode, binary, extra):
        result = subprocess.call(command, cwd=ROOT / 'lycaon', env=env)
        if result:
            return result
    return 0


if __name__ == '__main__':
    try:
        raise SystemExit(main(sys.argv[1:]))
    except ValueError as error:
        print(str(error), file=sys.stderr)
        raise SystemExit(2)
