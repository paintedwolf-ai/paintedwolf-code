"""Prepare pinned Python tools once for each interpreter and platform."""
from functools import cache
import hashlib
import os
from pathlib import Path
import platform
import shutil
import subprocess
import sys
import sysconfig
import tomllib
import venv

from artifact_paths import bin_dir


def requirement_inputs(path, ancestors=()):
    """Hash each included lock as well as its parent's requirement declaration."""
    path = path.resolve()
    if path in ancestors:
        raise ValueError(f"cyclic Python requirement include at {path}")
    contents = path.read_bytes()
    yield contents
    for line in contents.decode().splitlines():
        if line.startswith("-r "):
            yield from requirement_inputs(path.parent / line[3:].strip(), (*ancestors, path))


def _packaging():
    try:
        from packaging.specifiers import SpecifierSet
        from packaging.version import Version
    except ImportError:
        from pip._vendor.packaging.specifiers import SpecifierSet
        from pip._vendor.packaging.version import Version
    return SpecifierSet, Version


def version_satisfies(version_text, specifier):
    """Whether a PEP 440 version string satisfies a requires-python specifier."""
    if not isinstance(specifier, str) or not specifier.strip():
        raise ValueError(f"empty requires-python specifier: {specifier!r}")
    specifier_set, version_cls = _packaging()
    try:
        parsed_spec = specifier_set(specifier)
        parsed_version = version_cls(version_text)
    except Exception as error:
        raise ValueError(f"invalid requires-python specifier {specifier!r}: {error}") from error
    return parsed_version in parsed_spec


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


def same_interpreter(python):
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
         "import platform, sys, sysconfig; "
         "print(platform.python_version()); "
         "print(sys.version); "
         "print(sysconfig.get_platform())"],
        capture_output=True, text=True, check=True,
    )
    lines = result.stdout.splitlines()
    if len(lines) < 3:
        raise RuntimeError(f"unexpected interpreter probe output from {executable}")
    return lines[0], lines[1], lines[2]


def interpreter_identity(python=None):
    """(sys.version, sysconfig.get_platform()) for python (defaulting to sys.executable)."""
    if same_interpreter(python):
        return sys.version, sysconfig.get_platform()
    _, version_text, platform_name = _probe_interpreter(str(Path(python)))
    return version_text, platform_name


def _interpreter_version(python):
    if same_interpreter(python):
        return platform.python_version()
    version_text, _, _ = _probe_interpreter(str(Path(python)))
    return version_text


def _find_with_uv(spec):
    uv = shutil.which("uv")
    if not uv:
        return None
    # Prefer an already-installed matching runtime before downloading anything.
    found = subprocess.run([uv, "python", "find", "--no-python-downloads", spec], capture_output=True, text=True)
    if found.returncode == 0 and found.stdout.strip():
        return Path(found.stdout.strip().splitlines()[0])
    installed = subprocess.run([uv, "python", "install", spec], capture_output=True, text=True)
    if installed.returncode != 0:
        return None
    found = subprocess.run([uv, "python", "find", "--no-python-downloads", spec], capture_output=True, text=True)
    if found.returncode == 0 and found.stdout.strip():
        return Path(found.stdout.strip().splitlines()[0])
    return None


@cache
def _resolve_spec(spec):
    candidate = _find_with_uv(spec)
    if candidate is None:
        raise RuntimeError(
            f"no Python interpreter satisfies requires-python {spec!r} "
            f"(current: {platform.python_version()}); install a compatible Python or uv"
        )
    resolved_version = _interpreter_version(candidate)
    if not version_satisfies(resolved_version, spec):
        raise RuntimeError(f"selected Python {candidate} ({resolved_version}) does not satisfy requires-python {spec!r}")
    return candidate


def select_python(project_dir=None, *, spec=None):
    """Select an interpreter satisfying project_dir's pyproject.toml requires-python, preferring sys.executable."""
    required = spec if spec is not None else (declared_python_spec(project_dir) if project_dir is not None else None)
    if not required:
        return Path(sys.executable)
    if version_satisfies(platform.python_version(), required):
        return Path(sys.executable)
    return _resolve_spec(required)


# Site reads .pth files in order. Make dependencies visible before coverage starts.
SUITE_PATHS = "00-pw-suite.pth"


def suite_environment(home, packages, *, base_python=None, host_packages=False):
    """Keep the declared packages visible to isolated child interpreters.

    With host_packages the base interpreter's own packages, pip among them, follow the declared ones.
    """
    if same_interpreter(base_python):
        venv.EnvBuilder(system_site_packages=host_packages, with_pip=False, symlinks=os.name != "nt",
                        clear=True).create(home)
    else:
        subprocess.run([str(base_python), "-I", "-m", "venv", "--without-pip", "--clear",
                        *(["--system-site-packages"] if host_packages else []), str(home)], check=True)
    python = home / ("Scripts/python.exe" if os.name == "nt" else "bin/python3")
    purelib = Path(subprocess.run([str(python), "-I", "-c", "import sysconfig; print(sysconfig.get_paths()['purelib'])"],
                                  capture_output=True, text=True, check=True).stdout.strip())
    (purelib / SUITE_PATHS).write_text("".join(f"{Path(path).resolve()}\n" for path in packages))
    return python, purelib


def suite_has(packages):
    declaration = Path(sysconfig.get_path("purelib")) / SUITE_PATHS
    return declaration.is_file() and str(packages.resolve()) in declaration.read_text().splitlines()


def directory(requirements, python=None):
    version_text, platform_name = interpreter_identity(python)
    identity = hashlib.sha256(b"\0".join(requirement_inputs(requirements)) + version_text.encode() + platform_name.encode())
    return bin_dir() / f"python-tools-{identity.hexdigest()[:16]}"


def prepared(requirements, python=None):
    target = directory(requirements, python=python)
    if not (target / "ready").is_file():
        raise ValueError("Python tools require setup-dev preparation")
    return target


def provision(requirements, python=None):
    """The pinned packages of one requirements file for this interpreter, installed once (the network once)."""
    target = directory(requirements, python=python)
    if (target / "ready").exists():
        return target
    executable = sys.executable if same_interpreter(python) else str(Path(python))
    target.parent.mkdir(parents=True, exist_ok=True)
    with (target.parent / f"{target.name}.lock").open("a") as lock:
        if os.name != "nt":
            import fcntl
            fcntl.flock(lock, fcntl.LOCK_EX)
        if not (target / "ready").exists():
            staging = target.with_name(f"{target.name}.{os.getpid()}")
            shutil.rmtree(staging, ignore_errors=True)
            subprocess.run([executable, "-m", "pip", "install", "--disable-pip-version-check", "--no-input",
                            "--no-deps", "--target", str(staging), "-r", str(requirements)], check=True)
            shutil.rmtree(target, ignore_errors=True)
            os.replace(staging, target)
            (target / "ready").write_text(requirements.read_text())
    return target
