"""Stable out-of-tree path resolver for Painted Wolf Code artifacts, caches, and locks."""

import hashlib
import os
from pathlib import Path
import sys
import tempfile

# _CS_DARWIN_USER_TEMP_DIR in <unistd.h>.
DARWIN_USER_TEMP_DIR = 65537

COMPILER_CACHES = frozenset({"go", "decide", "document-core", "den", "generation-rust"})


def repo_slug(repo_root):
    """Deterministic directory slug for a repository checkout."""
    resolved = Path(repo_root).resolve()
    digest = hashlib.sha256(str(resolved).encode("utf-8")).hexdigest()[:12]
    return f"{resolved.name}-{digest}"


def _user_cache_base(environment):
    """Platform-standard cache directory root for `environment`."""
    if "XDG_CACHE_HOME" in environment and environment["XDG_CACHE_HOME"].strip():
        return Path(environment["XDG_CACHE_HOME"]) / "paintedwolf"
    if sys.platform == "darwin":
        return Path.home() / "Library" / "Caches" / "PaintedWolf"
    if os.name == "nt":
        local_app_data = environment.get("LOCALAPPDATA")
        base = Path(local_app_data) if local_app_data else Path.home() / "AppData" / "Local"
        return base / "PaintedWolf" / "Cache"
    return Path.home() / ".cache" / "paintedwolf"


def user_cache_base():
    """Platform-standard cache directory root."""
    return _user_cache_base(os.environ)


def _artifact_root(repo_root, environment):
    override = environment.get("PW_TEST_ARTIFACT_ROOT") or environment.get("PW_ARTIFACT_ROOT")
    if override and override.strip():
        return Path(override).resolve()
    return _user_cache_base(environment) / "artifacts" / repo_slug(repo_root)


def artifact_root(repo_root):
    """Artifact root for verification, logs, test outputs, and jobs."""
    return _artifact_root(repo_root, os.environ)


def bin_dir(repo_root=None):
    """User-wide directory for downloaded and pinned third-party tools."""
    override = os.environ.get("PW_BIN_DIR")
    if override and override.strip():
        return Path(override).resolve()
    return user_cache_base() / "bin"


def build_dir(repo_root):
    """Checkout-scoped directory for executables and stages compiled from this checkout."""
    override = os.environ.get("PW_BUILD_DIR")
    if override and override.strip():
        return Path(override).resolve()
    return artifact_root(repo_root) / "bin"


def _compiler_cache_dir(repo_root, environment):
    override = environment.get("PW_COMPILER_CACHE_DIR")
    if override and override.strip():
        return Path(override).resolve()
    return _artifact_root(repo_root, environment) / "compiler-cache"


def compiler_cache_dir(repo_root):
    """Checkout-scoped compiler intermediates retained across source snapshots."""
    return _compiler_cache_dir(repo_root, os.environ)


def compiler_cache_path(name, repo_root=None, *, environment=None):
    """Return the compiler cache directory for one named cache (`go`, `decide`, `document-core`, `den`, `generation-rust`)."""
    if name not in COMPILER_CACHES:
        raise ValueError(f"unknown compiler cache: {name}")
    env = os.environ if environment is None else environment
    root = Path(repo_root).resolve() if repo_root is not None else Path(__file__).resolve().parents[1]
    if name == "go":
        go_cache = env.get("GOCACHE")
        if go_cache and go_cache.strip():
            return Path(go_cache).resolve()
        if sys.platform == "darwin":
            return Path.home() / "Library" / "Caches" / "go-build"
        xdg = env.get("XDG_CACHE_HOME")
        if xdg and xdg.strip():
            return Path(xdg).resolve() / "go-build"
        return Path.home() / ".cache" / "go-build"
    if name == "den" and env.get("GITHUB_ACTIONS") == "true":
        cargo_dir = env.get("CARGO_TARGET_DIR")
        if cargo_dir and cargo_dir.strip():
            return Path(cargo_dir).resolve()
        return root / "lycaon-den" / "target"
    return _compiler_cache_dir(root, env) / name


def host_temp(environment):
    """The original temp volume survives nested stage and digest isolation."""
    return Path(environment.get("PW_HOST_TMPDIR") or environment.get("TMPDIR") or tempfile.gettempdir()).resolve()


def run_root(environment):
    # Compact directory name keeps physical AF_UNIX socket paths within platform sun_path limits.
    temp = host_temp(environment)
    if sys.platform == "darwin" and temp == Path(os.confstr(DARWIN_USER_TEMP_DIR)).resolve():
        # The per-user default takes half of that limit and nobody chose it; a configured TMPDIR is kept.
        temp = Path("/private/tmp")
    return temp / f"pw-r-{os.getuid()}"


def lock_root(repo_root):
    """Ephemeral lock directory in system temp storage."""
    override = os.environ.get("PW_LOCK_ROOT")
    if override and override.strip():
        return Path(override).resolve()
    slug = repo_slug(repo_root)
    if os.name == "nt":
        return Path(tempfile.gettempdir()) / "paintedwolf" / "locks" / slug
    uid = os.getuid() if hasattr(os, "getuid") else 0
    return Path(f"/tmp/paintedwolf-{uid}") / "locks" / slug


def main():
    if len(sys.argv) < 2:
        print("usage: artifact_paths.py {artifacts|bin|build|compiler-cache|locks|cache|run-root} [repo_root]", file=sys.stderr)
        return 1
    kind = sys.argv[1]
    repo_root = Path(sys.argv[2] if len(sys.argv) > 2 else ".").resolve()

    if kind == "artifacts":
        target = artifact_root(repo_root)
    elif kind == "bin":
        target = bin_dir(repo_root)
    elif kind == "build":
        target = build_dir(repo_root)
    elif kind == "compiler-cache":
        if len(sys.argv) > 2 and sys.argv[2] in COMPILER_CACHES:
            cache_repo = Path(sys.argv[3] if len(sys.argv) > 3 else ".").resolve()
            target = compiler_cache_path(sys.argv[2], cache_repo)
        else:
            target = compiler_cache_dir(repo_root)
    elif kind == "run-root":
        target = run_root(os.environ)
    elif kind == "locks":
        target = lock_root(repo_root)
    elif kind == "cache":
        target = user_cache_base()
    else:
        print(f"error: unknown path kind: {kind}", file=sys.stderr)
        return 1

    sys.stdout.write(str(target) + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
