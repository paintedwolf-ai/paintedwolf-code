"""Run a disposable, offline database journey against a staged native guest."""
import argparse
import json
import os
import shutil
import signal
import subprocess
from hashlib import sha256
from pathlib import Path
from tempfile import TemporaryDirectory

from smoke_journey import exercise, require, terminate


def digest(f):
    with f.open("rb") as stream:
        result = sha256()
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            result.update(chunk)
        return result.hexdigest()


def inventory(folder):
    return {f.relative_to(folder): digest(f) for f in folder.rglob("*") if f.is_file()}


def go(*args):
    return subprocess.check_output(["go", *map(str, args)], cwd="lycaon", env={**os.environ, "CGO_ENABLED": "1"}, text=True).strip()


def identify(binary, tags):
    info = json.loads(go("version", "-m", "-json", binary))
    settings = {item["Key"]: item.get("Value", "") for item in info["Settings"]}
    require(settings["CGO_ENABLED"] == "1" and settings["-trimpath"] == "true", "unexpected build settings")
    require(settings["-tags"] == tags and info["Path"] == "github.com/lycaon/lycaon/cmd/lycaon",
            "unexpected engine variant")
    print("engine", settings["GOOS"], settings["GOARCH"], tags, digest(binary), flush=True)
    return settings["GOOS"], settings["GOARCH"], info["GoVersion"], info["Deps"]


def baseline(exe, root):
    # No serve, keychain or user state for the shipping executable.
    output = subprocess.check_output([str(exe), "diagnostics", "schema-baseline"], cwd=root,
                                     env={"HOME": str(root), "PATH": str(root), "GOPROXY": "off"})
    return json.loads(output)


def run(root, core, payload, shipping):
    engine = root / "engine-root"
    if payload is None:
        require(shipping is None, "candidate requires the staged payload")
        payload = engine
        subprocess.run(["bash", "scripts/portable-python/stage-bundled.sh", "--root", str(engine)], check=True)
        shutil.copytree("lycaon-den/src-tauri/engine-root/gitengine", engine / "gitengine")
    elif payload != engine:
        shutil.copytree(payload / "portable-python", engine / "portable-python")
        shutil.copytree(payload / "gitengine", engine / "gitengine")
    shutil.copytree(payload / "schemas" if shipping else Path("schemas"), engine / "schemas")
    shutil.copytree("lycaon/config", root / "config")
    shutil.copy2(core, root / "pw-document-core")
    print("document", digest(core), flush=True)

    identity = go("run", "./cmd/portable-python-artifact", "-mode", "identity")
    require(identity, "missing native engine identity")
    go("run", "./cmd/portable-python-artifact", "-mode", "verify-bundle",
       "-root", engine, "-build-identity", identity)
    guest = engine / "portable-python"
    expected = inventory(guest)
    require(expected and all((guest / part).is_dir() for part in ("engine", "image")), "missing native guest")
    print("installed guest files", len(expected), flush=True)

    exe = root / "pw"
    flags = "-ldflags=-X github.com/lycaon/lycaon/internal/pythonruntime.engineBuildIdentityBase64=" + identity
    if shipping is None:
        # A standalone scheduler run has no prepared release binary.
        shipping = root / "shipping"
        go("build", "-trimpath", "-tags=paintedwolf_release", flags, "-o", shipping, "./cmd/lycaon")
    released = identify(shipping, "paintedwolf_release")
    tags = "paintedwolf_release,paintedwolf_performance"
    go("build", "-trimpath", "-tags=" + tags, flags, "-o", exe, "./cmd/lycaon")
    require(identify(exe, tags) == released, "isolated dependencies differ")
    current = baseline(shipping, root)
    require(current and current == baseline(exe, root), "isolated schema baseline differs")
    subprocess.run([str(exe), "diagnostics", "document-core"], cwd=root, check=True,
                   env={"HOME": str(root), "PATH": str(root)})
    exercise(root, exe, installed=True)
    require(inventory(guest) == expected, "installed guest changed")


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, terminate)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--core", required=True, type=Path)
    parser.add_argument("--payload")
    parser.add_argument("--shipping", type=Path)
    args = parser.parse_args()
    with TemporaryDirectory(prefix="pw-installed-") as directory:
        run(Path(directory).resolve(), args.core.resolve(strict=True),
            Path(args.payload).resolve(strict=True) if args.payload else None,
            args.shipping.resolve(strict=True) if args.shipping else None)
