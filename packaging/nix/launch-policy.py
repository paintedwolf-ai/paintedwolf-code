"""Build the protected launch policy from administrator-selected Nix outputs."""

import hashlib
import json
from pathlib import Path
import sys


def build(package, closure, bubblewrap_output):
    generation = package / "lib/painted-wolf-code"
    libraries = []
    executables = []
    helpers = ("WebKitWebProcess", "WebKitNetworkProcess", "WebKitGPUProcess")
    for output in sorted(set(closure)):
        if output == bubblewrap_output:
            bubblewrap = output / "bin/bwrap"
            if bubblewrap.is_file() and bubblewrap.resolve() == bubblewrap:
                executables.append(str(bubblewrap))
        if package == output:
            continue
        library = output / "lib"
        if library.is_dir() and not library.is_symlink():
            libraries.append(str(library))
        for name in helpers:
            path = output / "libexec/webkit2gtk-4.1" / name
            if path.is_file() and path.resolve() == path:
                executables.append(str(path))
    if not libraries or not all(any(Path(p).name == n for p in executables) for n in helpers[:2]):
        raise ValueError("protected desktop requires the selected WebKit helpers and native library roots")
    with (generation / "manifest.json").open("rb") as manifest:
        digest = hashlib.file_digest(manifest, "sha256").hexdigest()
    return {
        "version": 1,
        "generation_root": str(generation),
        "logical_install_root": str(generation),
        "manifest_sha256": digest,
        "library_roots": libraries,
        "system_executables": executables,
    }


if __name__ == "__main__":
    selected = Path(sys.argv[1])
    names = Path(sys.argv[2]).read_text().splitlines()
    print(json.dumps(build(selected, map(Path, names), Path(sys.argv[3])), separators=(",", ":")))
