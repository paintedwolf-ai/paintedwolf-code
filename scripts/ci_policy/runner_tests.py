"""Run verification unittest discovery with its pinned dependencies, or every declared script suite."""

import os
from pathlib import Path
import subprocess
import sys
import tempfile

SCRIPTS = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(SCRIPTS))
from toolchain import python_tools
import coverage_policy
import python_coverage
from verification_plan import EVERY_SUITE


def discovery_arguments(arguments):
    suite = coverage_policy.python_suites()["test:runner"]
    return ["unittest", "discover", "-s", str(SCRIPTS.parent / suite["start"]),
            "-p", suite["pattern"], *arguments]


def main(argv=None):
    if sys.version_info < (3, 11):
        raise SystemExit("Script verification requires Python 3.11 or newer")
    args = sys.argv[1:] if argv is None else argv
    suites = coverage_policy.python_suites()
    if args == ["--provision"]:
        requirements = SCRIPTS.parent / suites["test:runner"]["requirements"]
        python_tools.provision(requirements)
        return
    orphans = python_coverage.orphan_test_files(SCRIPTS.parent, suites)
    if orphans:
        raise SystemExit(f"Undiscovered script test file(s) not matched by any suite: {', '.join(orphans)}")
    if args == [EVERY_SUITE]:
        failed = python_coverage.run(SCRIPTS.parent, suites)
        if failed:
            raise SystemExit(f"Script suites failed: {', '.join(failed)}")
        return
    requirements = SCRIPTS.parent / suites["test:runner"]["requirements"]
    try:
        packages = python_tools.prepared(requirements)
    except ValueError as error:
        raise SystemExit(f"{error}; run ./task setup-dev -- --ci-inputs analysis") from error
    with tempfile.TemporaryDirectory(prefix="runner-") as directory:
        # A measured run needs its existing interpreter and coverage startup.
        python = Path(sys.executable)
        if not python_tools.suite_has(packages):
            # The suite exercises host tooling, such as pip provisioning, that runs under this interpreter.
            python, _ = python_tools.suite_environment(Path(directory) / "python", [packages], host_packages=True)
        env = {**os.environ, "PATH": f"{python.parent}{os.pathsep}{os.environ.get('PATH', '')}",
               "PYTHONPATH": os.pathsep.join((str(SCRIPTS.parent), str(SCRIPTS)))}
        status = subprocess.call([str(python), "-m", *discovery_arguments(args)], cwd=SCRIPTS.parent, env=env)
        if status:
            raise SystemExit(status)


if __name__ == "__main__":
    main()
