"""Exercise the candidate's isolated credential variant with its native guest."""
import os
import shutil
import subprocess
import sys
from hashlib import sha256
from pathlib import Path

from smoke_journey import exercise, require


def inventory(folder):
    return {f.relative_to(folder): sha256(f.read_bytes()).hexdigest()
            for f in folder.rglob("*") if f.is_file()}


def main(exe, payload):
    root = exe.parent
    core = root / "pw-document-core"
    shutil.copy2(Path(os.environ["LYCAON_DOCUMENT_CORE_BINARY"]), core)
    shutil.copytree("lycaon/config", root / "config")
    engine = root / "engine-root"
    shutil.copytree("schemas", engine / "schemas")
    shutil.copytree("lycaon-den/src-tauri/engine-root/gitengine", engine / "gitengine")
    guest = payload / "portable-python"
    expected = inventory(guest)
    require(expected and all((guest / part).is_dir() for part in ("engine", "image")), "missing native guest")
    if payload != engine:
        shutil.copytree(guest, engine / "portable-python")
    print("candidate", sha256(exe.read_bytes()).hexdigest(), "document", sha256(core.read_bytes()).hexdigest(),
          "guest files", len(expected), flush=True)
    subprocess.run([str(exe), "diagnostics", "document-core"], cwd=root, check=True,
                   env={"HOME": str(root), "PATH": str(root)})
    exercise(root, exe, installed=True)
    require(inventory(engine / "portable-python") == expected, "installed guest changed")


if __name__ == "__main__":
    main(*(Path(arg).resolve(strict=True) for arg in sys.argv[1:]))
