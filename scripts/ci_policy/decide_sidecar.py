"""Identify and verify the Bialy release asset prepared for native verification."""
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile


SCHEMA = 1
SOURCE_PATHS = (
    ".cargo", ".github/actions/setup-linux-native/packages.txt",
    "lycaon-den/.cargo", "lycaon-den/src-tauri/.cargo", "rust-toolchain.toml", "lycaon/internal/decide/native",
    "lycaon/internal/platformfloor/macos_floor.txt", "third_party/mlx",
    "scripts/build-decide.sh", "scripts/decide-features.sh", "scripts/stage-engine.sh",
    "scripts/ensure-tauri-binaries.sh", "scripts/toolchain/decide-environment.sh",
    "scripts/toolchain/rust-path-remap.sh", "scripts/toolchain/mlx-offline.cmake",
    "scripts/ci_policy/decide_sidecar.py",
)
PLATFORMS = {
    ("Linux", "X64", "ubuntu24"): ("x86_64-unknown-linux-gnu", "vulkan"),
    ("macOS", "ARM64", "macos15"): ("aarch64-apple-darwin", "mlx"),
}
BUILD_ENV = (
    "CARGO_ENCODED_RUSTFLAGS", "CARGO_HOME", "CARGO_TARGET_DIR", "RUSTUP_HOME",
    "CFLAGS", "CXXFLAGS", "CPPFLAGS", "LDFLAGS", "DEVELOPER_DIR", "SDKROOT",
    "MACOSX_DEPLOYMENT_TARGET", "VULKAN_SDK", "MLX_RS_METAL_PATH",
)
CONTROL_ENV = {
    "CARGO_BUILD_JOBS", "CARGO_NET_OFFLINE", "CARGO_PROFILE_DEV_DEBUG",
    "CARGO_PROFILE_TEST_DEBUG", "CARGO_TERM_COLOR", "RUST_TEST_THREADS",
}
OVERRIDE = re.compile(
    r"^(?:CARGO_|RUST|CMAKE_|PKG_CONFIG|CPPFLAGS|CFLAGS|CXXFLAGS|LDFLAGS|"
    r"CC(?:_|$)|CXX(?:_|$)|AR(?:_|$)|LD(?:_|$)|DYLD_|LIBRARY_PATH|CPATH|"
    r"C_INCLUDE_PATH|CPLUS_INCLUDE_PATH|MACOSX_|DEVELOPER_DIR|SDKROOT|"
    r"VULKAN_|CUBECL_|WGPU_|MLX_|BIALY_FEATURES)"
)


def output(command, cwd=None):
    return subprocess.check_output(command, cwd=cwd, stderr=subprocess.DEVNULL, timeout=8)


def source_digest(root, commit):
    entries = output(["git", "ls-tree", "--full-tree", "-rz", commit, "--", *SOURCE_PATHS], root)
    if not entries or any(row.startswith((b"120000 ", b"160000 ")) for row in entries.split(b"\0")):
        raise ValueError("unsupported build source layout")
    return hashlib.sha256(entries).hexdigest()


def head_commit(root):
    return output(["git", "rev-parse", "HEAD"], root).decode().strip()


def identity(root, features):
    root = root.resolve()
    env = os.environ
    # The shared runner forwards the checkout-level PW_ identity carrier.
    image_os, _, image_version = env.get("PW_PREPARED_DECIDE_IMAGE", "").partition("/")
    platform = (env.get("RUNNER_OS"), env.get("RUNNER_ARCH"), image_os)
    if (env.get("GITHUB_ACTIONS") != "true" or platform not in PLATFORMS or not image_version
            or any(OVERRIDE.match(name) and name not in BUILD_ENV and name not in CONTROL_ENV for name in env)):
        raise ValueError("unsupported build environment")
    den = root / "lycaon-den"
    tauri = den / "src-tauri"
    if Path.cwd() not in (root, tauri):
        raise ValueError("unsupported Cargo working directory")
    # The warmer starts at the repository root and Den verification starts in Tauri.
    # Only the root Cargo configuration is common to both discovery paths.
    if any((directory / ".cargo" / name).exists()
           for directory in (den, tauri) for name in ("config", "config.toml")):
        raise ValueError("nested Cargo configuration")
    cargo_home = Path(env.get("CARGO_HOME", Path.home() / ".cargo"))
    external_cargo = [cargo_home, *(directory / ".cargo" for directory in root.parents)]
    if any((directory / name).exists() for directory in external_cargo for name in ("config", "config.toml")):
        raise ValueError("external Cargo configuration")

    commit = head_commit(root)
    if commit != env.get("PW_SOURCE_SNAPSHOT_COMMIT"):
        raise ValueError("source is outside a captured slot")
    if output(["git", "status", "--porcelain", "-z", "--untracked-files=all",
               "--ignored", "--", *SOURCE_PATHS], root):
        raise ValueError("captured build inputs changed")
    if (output(["rustc", "--print", "host-tuple"], root).decode().strip(), features) != PLATFORMS[platform]:
        raise ValueError("unsupported feature or target")

    tools = [["rustc", "-vV"], ["cargo", "-V"], ["cc", "--version"], ["c++", "--version"], ["cmake", "--version"]]
    if platform[0] == "macOS":
        tools += [["xcrun", "--sdk", "macosx", "--show-sdk-path"], ["xcrun", "--sdk", "macosx", "--show-sdk-version"]]
    else:
        tools += [["ld", "--version"]]
    inputs = {
        "schema": SCHEMA, "source": source_digest(root, commit),
        "platform": platform, "image": image_version, "target": PLATFORMS[platform][0],
        "features": features, "cargo": ["build", "--locked", "--release", "--bin", "bialy"],
        "tools": [(shutil.which(tool[0]), output(tool, root).decode()) for tool in tools],
        "environment": {name: env.get(name) for name in BUILD_ENV},
    }
    key = hashlib.sha256(json.dumps(inputs, sort_keys=True).encode()).hexdigest()
    tree = output(["git", "rev-parse", "HEAD^{tree}"], root).decode().strip()
    return key, {"commit": commit, "tree": tree}


def file_digest(path):
    digest = hashlib.sha256()
    with path.open("rb") as contents:
        for chunk in iter(lambda: contents.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def expected_files(features):
    return ("bialy", "mlx.metallib") if features == "mlx" else ("bialy",)


def check(assets, key, features):
    manifest_path = assets / "manifest.json"
    if assets.is_symlink() or manifest_path.is_symlink():
        raise ValueError("invalid manifest path")
    manifest = json.loads(manifest_path.read_text())
    names = expected_files(features)
    producer = manifest["producer"]
    if (manifest["key"] != key or manifest["schema"] != SCHEMA or set(manifest["files"]) != set(names)
            or not isinstance(producer, dict) or set(producer) != {"commit", "tree"}
            or any(not re.fullmatch(r"[0-9a-f]{40}|[0-9a-f]{64}", value) for value in producer.values())):
        raise ValueError("invalid manifest")
    for name in names:
        path = assets / name
        if path.is_symlink() or not path.is_file() or file_digest(path) != manifest["files"][name]:
            raise ValueError("prepared file did not match its digest")


def publish(root, assets, key, features, binary, metal):
    actual, producer = identity(root, features)
    if actual != key:
        raise ValueError("build inputs changed while preparing the sidecar")
    if assets.exists():
        check(assets, key, features)
        return
    assets.parent.mkdir(parents=True, exist_ok=True)
    files = {}
    with tempfile.TemporaryDirectory(prefix=".prepared-", dir=assets.parent) as temp:
        directory = Path(temp)
        for name, source in zip(expected_files(features), (binary, metal)):
            shutil.copy2(source, directory / name)
            files[name] = file_digest(directory / name)
        (directory / "manifest.json").write_text(json.dumps({
            "schema": SCHEMA, "key": key, "producer": producer, "files": files,
        }, sort_keys=True) + "\n")
        directory.rename(assets)


def main():
    mode, *args = sys.argv[1:]
    try:
        if mode == "key":
            root, features = args
            print(identity(Path(root), features)[0])
        elif mode == "check":
            assets, key, features = args
            check(Path(assets), key, features)
        elif mode == "publish":
            root, assets, key, features, binary, metal = args
            publish(Path(root), Path(assets), key, features, Path(binary), Path(metal))
        else:
            raise ValueError("invalid mode")
    except (KeyError, TypeError, ValueError, OSError, subprocess.SubprocessError):
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
