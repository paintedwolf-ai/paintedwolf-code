"""Prepare pinned Python tools once for each interpreter and platform."""
from functools import cache
import hashlib
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import sysconfig
import tomllib

from artifact_paths import bin_dir

_CLAUSE_RE = re.compile(r"^\s*(===|==|!=|<=|>=|~=|<|>)\s*(\d+(?:\.\d+)*(?:\.\*)?)\s*$")


def _parse_version(text):
    parts = [int(piece) for piece in text.split(".")]
    while len(parts) < 3:
        parts.append(0)
    return tuple(parts[:3])


def version_satisfies(version, specifier):
    """Whether (major, minor, micro) satisfies a PEP 440 comma-separated requires-python specifier."""
    current = tuple(version[:3])
    clauses = [clause.strip() for clause in specifier.split(",") if clause.strip()]
    if not clauses:
        raise ValueError(f"empty requires-python specifier: {specifier!r}")
    for clause in clauses:
        match = _CLAUSE_RE.match(clause)
        if not match:
            raise ValueError(f"unsupported requires-python clause {clause!r} in {specifier!r}")
        op, raw = match.groups()
        wildcard = raw.endswith(".*")
        if wildcard:
            if op not in ("==", "!="):
                raise ValueError(f"wildcard only allowed with == or != in {clause!r}")
            prefix = tuple(int(piece) for piece in raw[:-2].split("."))
            matched = current[:len(prefix)] == prefix
            if (op == "==" and not matched) or (op == "!=" and matched):
                return False
            continue
        target = _parse_version(raw)
        if op == "~=":
            raw_parts = [int(piece) for piece in raw.split(".")]
            if len(raw_parts) < 2:
                raise ValueError(f"compatible release ~= requires at least major.minor in {clause!r}")
            upper = list(raw_parts[:-1])
            upper[-1] += 1
            while len(upper) < 3:
                upper.append(0)
            if not (current >= target and current < tuple(upper[:3])):
                return False
        elif op in ("==", "==="):
            if current != target:
                return False
        elif op == "!=":
            if current == target:
                return False
        elif op == ">=":
            if current < target:
                return False
        elif op == "<=":
            if current > target:
                return False
        elif op == ">":
            if current <= target:
                return False
        elif op == "<":
            if current >= target:
                return False
    return True


def declared_python_spec(project_dir):
    """The [project].requires-python specifier declared by project_dir/pyproject.toml, if any."""
    manifest = Path(project_dir) / "pyproject.toml"
    if not manifest.is_file():
        return None
    data = tomllib.loads(manifest.read_text(encoding="utf-8"))
    spec = data.get("project", {}).get("requires-python")
    if spec is None:
        return None
    if not isinstance(spec, str) or not spec.strip():
        raise ValueError(f"invalid requires-python in {manifest}")
    return spec.strip()


def _same_interpreter(python):
    if python is None:
        return True
    try:
        return Path(python).resolve() == Path(sys.executable).resolve()
    except OSError:
        return str(python) == sys.executable


@cache
def _probe_interpreter(executable):
    result = subprocess.run(
        [executable, "-I", "-c",
         "import sys, sysconfig; "
         "print(f'{sys.version_info[0]}.{sys.version_info[1]}.{sys.version_info[2]}'); "
         "print(sys.version); "
         "print(sysconfig.get_platform())"],
        capture_output=True, text=True, check=True,
    )
    lines = result.stdout.splitlines()
    if len(lines) < 3:
        raise RuntimeError(f"unexpected interpreter probe output from {executable}")
    version_tuple = tuple(int(part) for part in lines[0].split(".")[:3])
    return version_tuple, lines[1], lines[2]


def interpreter_identity(python=None):
    """(sys.version, sysconfig.get_platform()) for python (defaulting to sys.executable)."""
    if _same_interpreter(python):
        return sys.version, sysconfig.get_platform()
    _, version_text, platform_name = _probe_interpreter(str(Path(python)))
    return version_text, platform_name


def _interpreter_version(python):
    if _same_interpreter(python):
        return tuple(sys.version_info[:3])
    version_tuple, _, _ = _probe_interpreter(str(Path(python)))
    return version_tuple


def _find_with_uv(spec):
    uv = shutil.which("uv")
    if not uv:
        return None
    for command in ([uv, "python", "find", spec], [uv, "python", "install", spec]):
        if command[2] == "find":
            found = subprocess.run(command, capture_output=True, text=True)
            if found.returncode == 0 and found.stdout.strip():
                return Path(found.stdout.strip().splitlines()[0])
        else:
            installed = subprocess.run(command, capture_output=True, text=True)
            if installed.returncode != 0:
                return None
            found = subprocess.run([uv, "python", "find", spec], capture_output=True, text=True)
            if found.returncode == 0 and found.stdout.strip():
                return Path(found.stdout.strip().splitlines()[0])
    return None


def _find_on_path(spec):
    for minor in range(20, 7, -1):
        candidate = shutil.which(f"python3.{minor}")
        if not candidate:
            continue
        try:
            if version_satisfies(_interpreter_version(candidate), spec):
                return Path(candidate)
        except (OSError, subprocess.SubprocessError, ValueError):
            continue
    return None


@cache
def _resolve_spec(spec):
    candidate = _find_with_uv(spec) or _find_on_path(spec)
    if candidate is None:
        current = ".".join(str(part) for part in sys.version_info[:3])
        raise RuntimeError(
            f"no Python interpreter satisfies requires-python {spec!r} "
            f"(current: {current}); install a compatible Python or uv"
        )
    resolved_version = _interpreter_version(candidate)
    if not version_satisfies(resolved_version, spec):
        found = ".".join(str(part) for part in resolved_version)
        raise RuntimeError(f"selected Python {candidate} ({found}) does not satisfy requires-python {spec!r}")
    return candidate


def select_python(project_dir=None, *, spec=None):
    """Select an interpreter satisfying project_dir's pyproject.toml requires-python, preferring sys.executable."""
    required = spec if spec is not None else (declared_python_spec(project_dir) if project_dir is not None else None)
    if not required:
        return Path(sys.executable)
    if version_satisfies(sys.version_info[:3], required):
        return Path(sys.executable)
    return _resolve_spec(required)


def directory(requirements, python=None):
    version_text, platform_name = interpreter_identity(python)
    identity = hashlib.sha256(requirements.read_bytes() + version_text.encode() + platform_name.encode())
    return bin_dir() / f"python-tools-{identity.hexdigest()[:16]}"


def prepared(requirements, python=None):
    target = directory(requirements, python=python)
    if not (target / "ready").is_file():
        raise ValueError("Python tools require setup-dev preparation")
    return target


def _install_command(requirements, staging, python=None):
    executable = sys.executable if _same_interpreter(python) else str(Path(python))
    if not _same_interpreter(python):
        check_pip = subprocess.run([executable, "-I", "-c", "import pip"], capture_output=True)
        if check_pip.returncode != 0:
            uv = shutil.which("uv")
            if uv:
                return [uv, "pip", "install", "--python", executable, "--index-strategy", "unsafe-best-match",
                        "--no-deps", "--target", str(staging), "-r", str(requirements)]
    return [executable, "-m", "pip", "install", "--disable-pip-version-check", "--no-input",
            "--no-deps", "--target", str(staging), "-r", str(requirements)]


def provision(requirements, python=None):
    """The pinned packages of one requirements file for this interpreter, installed once (the network once)."""
    target = directory(requirements, python=python)
    if (target / "ready").exists():
        return target
    target.parent.mkdir(parents=True, exist_ok=True)
    with (target.parent / f"{target.name}.lock").open("a") as lock:
        if os.name != "nt":
            import fcntl
            fcntl.flock(lock, fcntl.LOCK_EX)
        if not (target / "ready").exists():
            staging = target.with_name(f"{target.name}.{os.getpid()}")
            shutil.rmtree(staging, ignore_errors=True)
            subprocess.run(_install_command(requirements, staging, python=python), check=True)
            shutil.rmtree(target, ignore_errors=True)
            os.replace(staging, target)
            (target / "ready").write_text(requirements.read_text())
    return target
