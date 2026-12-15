"""Statement coverage of scripts Python under the declared Python suites.

Suites run under a disposable virtual environment whose startup hook starts
coverage.py in every interpreter it launches, so a child started as `python3`
from PATH or as `sys.executable` is measured even with a cleared environment
or `-I`. A fixture that copies a script into a disposable `scripts/` tree is
credited to the source it copied: a measured file counts for a changed source
when its path ends with that source's repository path.
"""

from contextlib import contextmanager
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import venv

from coverage_policy import is_test_code
from toolchain import python_tools

REQUIREMENTS = Path(__file__).resolve().with_name("requirements.txt")
STARTUP = """import os, sys
sys.path.extend({tools!r})
os.environ["COVERAGE_PROCESS_START"] = {rc!r}
# A parent's coverage.py hands an exec'd child its own configuration this way; this hook decides.
os.environ.pop("COVERAGE_PROCESS_CONFIG", None)
try:
    import coverage
    if coverage.process_startup() is not None:
        # The gate refuses a run in which no measured process recorded that coverage started.
        open(os.path.join({data!r}, "started.%d" % os.getpid()), "a").close()
except Exception:
    pass
"""


def sources(root, paths):
    """Changed handwritten scripts Python, without test code."""
    out = []
    for path in paths:
        source = Path(path)
        if (source.parts[0] == "scripts" and source.suffix == ".py" and not is_test_code(source)
                and (Path(root) / source).is_file()):
            out.append(path)
    return out


def requirement_files(root, suites):
    requirements = [Path(root) / suite["requirements"] for suite in suites.values() if suite.get("requirements")]
    return list(dict.fromkeys([REQUIREMENTS, *requirements]))


def suite_python(root, suite):
    """The interpreter satisfying a suite's pyproject.toml requires-python, or sys.executable."""
    return python_tools.select_python(Path(root) / suite["start"].rstrip("/"))


def provision_targets(root, suites):
    """Deduplicated (requirements_path, interpreter) pairs needed by the parent reader and every suite."""
    root = Path(root)
    targets = [(REQUIREMENTS, Path(sys.executable))]
    for suite in suites.values():
        python = suite_python(root, suite)
        targets.append((REQUIREMENTS, python))
        if suite.get("requirements"):
            targets.append((root / suite["requirements"], python))
    return list(dict.fromkeys(targets))


def environment(work, tools, files, *, base_python=None, data=None):
    """An interpreter whose every process records `files` into data (default work/data)."""
    if data is None:
        data = work / "data"
        data.mkdir(parents=True)
    else:
        data.mkdir(parents=True, exist_ok=True)
    rc = work / "coveragerc"
    rc.parent.mkdir(parents=True, exist_ok=True)
    include = "".join(f"\n    */{path}" for path in files)
    rc.write_text(f"[run]\ndata_file = {data / '.coverage'}\nparallel = True\nsigterm = True\n"
                  f"patch = _exit, execv, fork\ninclude ={include}\n")
    home = work / "python"
    if python_tools.same_interpreter(base_python):
        venv.EnvBuilder(with_pip=False, symlinks=os.name != "nt", clear=True).create(home)
    else:
        subprocess.run([str(base_python), "-I", "-m", "venv", "--without-pip", "--clear", str(home)], check=True)
    python = home / ("Scripts/python.exe" if os.name == "nt" else "bin/python3")
    purelib = Path(subprocess.run([str(python), "-I", "-c", "import sysconfig; print(sysconfig.get_paths()['purelib'])"],
                                  capture_output=True, text=True, check=True).stdout.strip())
    startup = STARTUP.format(tools=[str(t) for t in tools], rc=str(rc), data=str(data))
    (purelib / "_pw_coverage_startup.py").write_text(startup)
    (purelib / "_pw_coverage_startup.pth").write_text("import _pw_coverage_startup\n")
    return python, data


class Measurement:
    """Statements of one source and which of them any measured process executed."""

    def __init__(self, parser, executed):
        self.parser = parser
        self.statements = parser.statements
        self.executed = parser.translate_lines(executed) & self.statements

    def changed(self, lines):
        """(changed lines, covered) for each statement a changed line belongs to."""
        grouped = {}
        for line in lines:
            for statement in self.parser.translate_lines({line}) & self.statements:
                grouped.setdefault(statement, set()).add(line)
        return [(grouped[statement], statement in self.executed) for statement in sorted(grouped)]


def executed_lines(data, files):
    """Lines each changed source ran in any measured process, wherever that process found its copy."""
    # Reading data files leaves a measured gate process alone; a second Coverage object would stop it saving.
    from coverage import CoverageData
    from coverage.exceptions import DataError
    executed = {path: set() for path in files}
    for file in sorted(data.glob(".coverage.*")):
        recorded = CoverageData(str(file))
        try:
            recorded.read()
        except DataError:
            continue  # A process killed while saving leaves a partial file.
        for measured in recorded.measured_files():
            normalized = measured.replace(os.sep, "/")
            for path in files:
                if normalized.endswith("/" + path):
                    executed[path].update(recorded.lines(measured) or ())
    return executed


def suite_command(python, root, name, suite):
    """A suite's declared entry point, such as the runner's, which pins the workflow parser; otherwise discovery."""
    if suite.get("entry"):
        return [str(python), str(Path(root) / suite["entry"])]
    return [str(python), "-m", "unittest", "discover", "-s", suite["start"].rstrip("/"), "-p", suite["pattern"]]


@contextmanager
def _scoped_python_env(python, env):
    """Expose a non-default selected interpreter as python3/python on PATH for one child only."""
    if python_tools.same_interpreter(python):
        yield env
        return
    with tempfile.TemporaryDirectory(prefix="pw-python-bin-") as shim_dir:
        shim = Path(shim_dir)
        target = Path(python)
        if os.name == "nt":
            for name in ("python3.bat", "python.bat"):
                (shim / name).write_text(f'@"{target}" %*\n')
        else:
            for name in ("python3", "python"):
                (shim / name).symlink_to(target)
        child_env = {**env, "PATH": f"{shim}{os.pathsep}{env.get('PATH', '')}"}
        yield child_env


def run(root, suites):
    """Run every suite with only its own pinned requirements, unmeasured, and return the names that failed."""
    root = Path(root)
    failed = []
    for name, suite in sorted(suites.items()):
        python = suite_python(root, suite)
        # Coverage tools stay off the path: suites assert what happens when coverage.py is absent.
        paths = [str(python_tools.provision(root / suite["requirements"], python=python))] if suite.get("requirements") else []
        paths += filter(None, [os.environ.get("PYTHONPATH")])
        base_env = {**os.environ, "PYTHONPATH": os.pathsep.join(paths)}
        print(f"Script tests: {name}: unittest discover -s {suite['start']} -p '{suite['pattern']}'", flush=True)
        with _scoped_python_env(python, base_env) as env:
            if subprocess.call(suite_command(python, root, name, suite), cwd=root, env=env) != 0:
                failed.append(name)
    return failed


def measure(root, files, suites, work, *, suite_env=None):
    """{path: Measurement, or the error that kept it from being read} under every suite whose tree holds a changed
    source; None when a suite fails."""
    root = Path(root)
    selected = []
    for name, suite in sorted(suites.items()):
        start = suite["start"].rstrip("/")
        if any(path.startswith(start + "/") for path in files):
            selected.append((name, suite))
    reader_tools = python_tools.provision(REQUIREMENTS)
    shutil.rmtree(work, ignore_errors=True)
    data = work / "data"
    data.mkdir(parents=True)
    venvs = {}
    for name, suite in selected:
        start = suite["start"].rstrip("/")
        base_python = suite_python(root, suite)
        req_list = [REQUIREMENTS]
        if suite.get("requirements"):
            req_list.append(root / suite["requirements"])
        key = (base_python, tuple(req_list))
        if key not in venvs:
            tools = [python_tools.provision(req, python=base_python) for req in req_list]
            venv_work = work / f"env-{len(venvs)}"
            python, _ = environment(venv_work, tools, files, base_python=base_python, data=data)
            venvs[key] = python
        python = venvs[key]
        env = {**os.environ, **(suite_env or {}), "PATH": f"{python.parent}{os.pathsep}{os.environ.get('PATH', '')}"}
        print(f"Changed coverage (Python): {name}: unittest discover -s {start} -p '{suite['pattern']}'", flush=True)
        if subprocess.call(suite_command(python, root, name, suite), cwd=root, env=env) != 0:
            return None
    if not any(data.glob("started.*")):
        missing = RuntimeError("coverage.py did not start in any measured suite process")
        return {path: missing for path in files}
    if str(reader_tools) not in sys.path:
        sys.path.append(str(reader_tools))
    from coverage.exceptions import CoverageException
    from coverage.parser import PythonParser
    executed = executed_lines(data, files)
    out = {}
    for path in files:
        try:
            # No exclusions: changed code has no pragma that opts it out of measurement.
            parser = PythonParser(filename=str(root / path), exclude=None)
            parser.parse_source()
            out[path] = Measurement(parser, executed[path])
        except CoverageException as error:
            out[path] = error
    return out
