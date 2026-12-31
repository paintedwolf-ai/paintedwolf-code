"""Statement coverage of scripts Python under the declared Python suites.

Suites run under a disposable virtual environment whose startup hook starts
coverage.py in every interpreter it launches, so a child started as `python3`
from PATH or as `sys.executable` is measured even with a cleared environment
or `-I`. A fixture that copies a script into a disposable `scripts/` tree is
credited to the source it copied: a measured file counts for a changed source
when its path ends with that source's repository path.
"""

from contextlib import contextmanager
import fnmatch
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

from coverage_policy import is_test_code
from toolchain import python_tools

REQUIREMENTS = Path(__file__).resolve().with_name("requirements.txt")
STARTUP = """import atexit, hashlib, json, os, sys
_pw_prev_cov_start = os.environ.get("COVERAGE_PROCESS_START")
os.environ["COVERAGE_PROCESS_START"] = {rc!r}
# A parent's coverage.py hands an exec'd child its own configuration this way; this hook decides.
os.environ.pop("COVERAGE_PROCESS_CONFIG", None)
try:
    import coverage
    _pw_cov = coverage.process_startup()
    if _pw_cov is not None:
        # The gate refuses a run in which no measured process recorded that coverage started.
        open(os.path.join({data!r}, "started.%d" % os.getpid()), "a").close()
        def _pw_record_digests(_cov=_pw_cov, _data={data!r}):
            try:
                digests = {{}}
                for _path in _cov.get_data().measured_files():
                    try:
                        with open(_path, "rb") as _fh:
                            digests[_path] = hashlib.sha256(_fh.read()).hexdigest()
                    except OSError:
                        continue
                if digests:
                    _out = os.path.join(_data, "digests.%d.json" % os.getpid())
                    with open(_out, "w", encoding="utf-8") as _fh:
                        json.dump(digests, _fh)
            except Exception:
                pass
        atexit.register(_pw_record_digests)
except Exception:
    pass
finally:
    if _pw_prev_cov_start is None:
        os.environ.pop("COVERAGE_PROCESS_START", None)
    else:
        os.environ["COVERAGE_PROCESS_START"] = _pw_prev_cov_start
    del _pw_prev_cov_start
"""

_PINNED_READER = r"""
import hashlib, json, os, sys
from pathlib import Path
from coverage import CoverageData
from coverage.exceptions import CoverageException, DataError
from coverage.parser import PythonParser

root = Path(sys.argv[1])
data = Path(sys.argv[2])
files = json.loads(sys.argv[3])

expected_hashes = {}
for path in files:
    try:
        expected_hashes[path] = hashlib.sha256((root / path).read_bytes()).hexdigest()
    except OSError:
        expected_hashes[path] = None

recorded_hashes = {}
for digest_file in sorted(data.glob("digests.*.json")):
    try:
        doc = json.loads(digest_file.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        continue
    if isinstance(doc, dict):
        for measured, digest in doc.items():
            if isinstance(measured, str) and isinstance(digest, str):
                recorded_hashes.setdefault(measured, set()).add(digest)
                recorded_hashes.setdefault(measured.replace(os.sep, "/"), set()).add(digest)

executed = {path: set() for path in files}
for cov_file in sorted(data.glob(".coverage.*")):
    recorded = CoverageData(str(cov_file))
    try:
        recorded.read()
    except DataError:
        continue
    for measured in recorded.measured_files():
        normalized = measured.replace(os.sep, "/")
        for path in files:
            if not normalized.endswith("/" + path):
                continue
            expected = expected_hashes.get(path)
            if expected is None:
                continue
            actual = None
            try:
                actual = hashlib.sha256(Path(measured).read_bytes()).hexdigest()
            except OSError:
                pass
            if actual is not None:
                if actual != expected:
                    continue
            else:
                if expected not in recorded_hashes.get(measured, ()) and expected not in recorded_hashes.get(normalized, ()):
                    continue
            executed[path].update(recorded.lines(measured) or ())

out = {}
for path in files:
    try:
        parser = PythonParser(filename=str(root / path), exclude=None)
        parser.parse_source()
        statements = sorted(parser.statements)
        ran = sorted(parser.translate_lines(executed[path]) & parser.statements)
        line_map = {}
        for line in range(1, parser.text.count("\n") + 2):
            mapped = sorted(parser.translate_lines({line}) & parser.statements)
            if mapped:
                line_map[str(line)] = mapped
        out[path] = {"statements": statements, "executed": ran, "line_map": line_map}
    except CoverageException as error:
        out[path] = {"error": str(error)}

print(json.dumps(out))
"""


def sources(root, paths):
    """Changed handwritten scripts Python, without test code."""
    out = []
    for path in paths:
        source = Path(path)
        if (source.parts and source.parts[0] == "scripts" and source.suffix == ".py" and not is_test_code(source)
                and (Path(root) / source).is_file()):
            out.append(path)
    return out


def _suite_matches_test(path: Path, suite: dict) -> bool:
    start = Path(suite["start"].rstrip("/"))
    return path.is_relative_to(start) and fnmatch.fnmatch(path.name, suite["pattern"])


def suites_for_tests(root, paths, suites):
    """Declared suites that discover any changed Python test file under scripts/."""
    root = Path(root)
    selected = {}
    for raw in paths:
        rel = Path(raw)
        if (not rel.parts or rel.parts[0] != "scripts" or rel.suffix != ".py"
                or not is_test_code(rel) or not (root / rel).is_file()):
            continue
        for name, suite in sorted(suites.items()):
            if _suite_matches_test(rel, suite):
                selected[name] = suite
    return selected


def orphan_test_files(root, suites):
    """Return sorted scripts/**/test_*.py files not discovered by any declared suite."""
    root = Path(root)
    scripts_dir = root / "scripts"
    if not scripts_dir.is_dir():
        return []
    skip_dirs = {"__pycache__", ".venv", "venv", "node_modules", ".git"}
    orphans = []
    for candidate in sorted(scripts_dir.rglob("test_*.py")):
        rel = candidate.relative_to(root)
        if any(part in skip_dirs for part in rel.parts):
            continue
        if not any(_suite_matches_test(rel, suite) for suite in suites.values()):
            orphans.append(rel.as_posix())
    return orphans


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
    python, purelib = python_tools.suite_environment(work / "python", tools, base_python=base_python)
    startup = STARTUP.format(rc=str(rc), data=str(data))
    (purelib / "_pw_coverage_startup.py").write_text(startup)
    (purelib / "_pw_coverage_startup.pth").write_text("import _pw_coverage_startup\n")
    return python, data


class Measurement:
    """Statements of one source and which of them any measured process executed."""

    def __init__(self, parser, executed, *, statements=None, line_map=None):
        self.parser = parser
        if parser is not None:
            self.statements = parser.statements
            self.executed = parser.translate_lines(executed) & self.statements
            self._line_map = None
        else:
            self.statements = set(statements or ())
            self.executed = set(executed or ()) & self.statements
            self._line_map = {int(k): set(v) for k, v in (line_map or {}).items()}

    def changed(self, lines):
        """(changed lines, covered) for each statement a changed line belongs to."""
        grouped = {}
        for line in lines:
            if self.parser is not None:
                mapped = self.parser.translate_lines({line}) & self.statements
            else:
                mapped = self._line_map.get(line, set()) & self.statements
            for statement in mapped:
                grouped.setdefault(statement, set()).add(line)
        return [(grouped[statement], statement in self.executed) for statement in sorted(grouped)]


def executed_lines(data, files, *, root=None):
    """Lines each changed source ran in any measured process, matching exact file content when root is given."""
    # Reading data files leaves a measured gate process alone; a second Coverage object would stop it saving.
    from coverage import CoverageData
    from coverage.exceptions import DataError
    expected_hashes = {}
    recorded_hashes = {}
    if root is not None:
        root_path = Path(root)
        for path in files:
            try:
                expected_hashes[path] = hashlib.sha256((root_path / path).read_bytes()).hexdigest()
            except OSError:
                expected_hashes[path] = None
        for digest_file in sorted(data.glob("digests.*.json")):
            try:
                doc = json.loads(digest_file.read_text(encoding="utf-8"))
            except (OSError, ValueError):
                continue
            if isinstance(doc, dict):
                for measured, digest in doc.items():
                    if isinstance(measured, str) and isinstance(digest, str):
                        recorded_hashes.setdefault(measured, set()).add(digest)
                        recorded_hashes.setdefault(measured.replace(os.sep, "/"), set()).add(digest)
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
                if not normalized.endswith("/" + path):
                    continue
                if root is not None:
                    expected = expected_hashes.get(path)
                    if expected is None:
                        continue
                    actual = None
                    try:
                        actual = hashlib.sha256(Path(measured).read_bytes()).hexdigest()
                    except OSError:
                        pass
                    if actual is not None:
                        if actual != expected:
                            continue
                    elif (expected not in recorded_hashes.get(measured, ())
                          and expected not in recorded_hashes.get(normalized, ())):
                        continue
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


def _read_in_pinned_env(root, data, files, work, reader_tools):
    """Read coverage data and parse statements inside the pinned coverage virtual environment."""
    reader_python, _ = python_tools.suite_environment(work / "reader-python", [reader_tools])
    env = {k: v for k, v in os.environ.items() if k != "PYTHONPATH"}
    proc = subprocess.run(
        [str(reader_python), "-I", "-c", _PINNED_READER, str(root), str(data), json.dumps(list(files))],
        capture_output=True,
        text=True,
        env=env,
    )
    if proc.returncode != 0:
        err = RuntimeError(f"pinned coverage reader failed ({proc.returncode}): {proc.stderr.strip()}")
        return {path: err for path in files}
    payload = json.loads(proc.stdout)
    out = {}
    for path in files:
        entry = payload.get(path)
        if not isinstance(entry, dict) or "error" in entry:
            out[path] = RuntimeError(entry["error"] if isinstance(entry, dict) and "error" in entry else "missing measurement")
        else:
            out[path] = Measurement(
                None,
                entry["executed"],
                statements=entry["statements"],
                line_map=entry["line_map"],
            )
    return out


def measure(root, files, suites, work, *, suite_env=None, extra_suites=None):
    """{path: Measurement, or the error that kept it from being read} under every suite whose tree holds a changed
    source (plus any extra_suites for changed test files); None when a suite fails."""
    root = Path(root)
    selected_map = dict(extra_suites or {})
    for name, suite in sorted(suites.items()):
        start = suite["start"].rstrip("/")
        if any(path.startswith(start + "/") for path in files):
            selected_map[name] = suite
    selected = sorted(selected_map.items())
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
    return _read_in_pinned_env(root, data, files, work, reader_tools)
