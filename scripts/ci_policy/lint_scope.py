"""Run Go analysis over an explicit scope."""
import argparse
import os
from pathlib import Path
import subprocess
import sys

from verification_lifecycle.go_flags import cgo_analysis_environment
from verification_plan import go_selection, validate_selection

ROOT = Path(__file__).resolve().parents[2]


def analysis_width(workers):
    """Bound the analyzer pool independently of the Go package loader."""
    if workers < 1:
        raise ValueError('lint worker grant must be positive')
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
    raw_workers = os.environ.get('PW_TEST_WORKERS', '1')
    try:
        granted = int(raw_workers)
    except ValueError as error:
        raise ValueError(f'PW_TEST_WORKERS must be a positive integer, not {raw_workers!r}') from error
    width = analysis_width(granted)
    if options.concurrency is not None:
        if options.concurrency < 0:
            raise ValueError('lint concurrency cannot be negative')
        if options.concurrency > granted:
            raise ValueError(f'lint concurrency {options.concurrency} exceeds granted workers ({granted})')
        if options.concurrency > 0:
            width = min(width, options.concurrency)
    return [[binary, 'run', f'--concurrency={width}', *flags, *packages]]


def main(arguments):
    mode, binary, *extra = arguments
    go_dir = ROOT / 'lycaon'
    env = cgo_analysis_environment(os.environ, go_dir)
    for command in commands(mode, binary, extra):
        result = subprocess.call(command, cwd=go_dir, env=env)
        if result:
            return result
    return 0


if __name__ == '__main__':
    try:
        raise SystemExit(main(sys.argv[1:]))
    except ValueError as error:
        print(str(error), file=sys.stderr)
        raise SystemExit(2)
