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

from smoke_journey import Script, exercise, require, serve, terminate
from scripted_provider import configure, local_endpoint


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


def upgrade(root, source, exe, tags, flags):
    # The prior sidecar needs its own released schemas and Git. It never
    # executes guest Python. Only the document-core path is shared.
    git = ["git", "-C", str(source)]
    require(not subprocess.check_output([*git, "status", "--porcelain"]), "dirty upgrade source")
    print("prior revision", subprocess.check_output([*git, "rev-parse", "HEAD"], text=True).strip(), flush=True)
    previous = root / "previous" / "pw"
    shutil.copytree(source / "lycaon/config", previous.parent / "config")
    shutil.copy2(root / "pw-document-core", previous.parent)
    payload = previous.parent / "engine-root"
    shutil.copytree(source / "schemas", payload / "schemas")
    subprocess.run(["bash", "scripts/gitengine-fetch.sh"], cwd=source, check=True,
                   env={**os.environ, "GITENGINE_DEST": str(payload / "gitengine")})
    subprocess.run(["go", "build", "-trimpath", "-tags=" + tags, flags, "-o", previous, "./cmd/lycaon"],
                   cwd=source / "lycaon", env={**os.environ, "CGO_ENABLED": "1"}, check=True)
    identify(previous, tags)
    old = baseline(previous, root)
    released = json.loads(Path("lycaon/internal/db/released-baselines.json").read_bytes())
    require(any(old["revision"] == row["revision"] and old["shape"] == row["shape"] for row in released),
            "upgrade checkout must match a released store baseline")
    print("verified prior baseline", old["revision"], old["shape"], flush=True)
    home = root / "upgrade"
    with serve(root, previous, home, installed=True) as client:
        project = client.request("/v1/projects", {"draft": True})
        session = client.request("/v1/sessions", dict(project_id=project["id"], posture="build"))["id"]
        client.wait_session_ready(session)
    script = Script()
    with local_endpoint(script) as (base, _), serve(root, exe, home, installed=True) as client:
        configure(client, base)
        client.request("/v1/sessions/" + session, {"mode": "agent"}, method="PATCH")
        url = "/v1/projects/" + project["id"]
        root_id = project["roots"][0]["id"]
        require(client.request(url)["roots"][0]["id"] == root_id, "upgrade lost the draft")
        script.command(client, session, """sqlite3 "$db/Draft.db" "CREATE TABLE notes(n); INSERT INTO notes VALUES(1); SELECT 'saved='||n FROM notes;" """, "saved=1")
        dest = root / "Draft"
        dest.mkdir()
        client.request(url + "/promotion", {"root_path": str(dest)})
        after = client.request(url)
        require(not after["is_draft"] and after["roots"][0]["id"] == root_id, "same-name promotion rebound root")
        script.command(client, session, """sqlite3 "$db/Draft.db" "SELECT 'retained='||n FROM notes;" """, "retained=1")
    print("verified previous draft upgrade and same-name promotion", flush=True)
    return previous


def run(root, core, payload, shipping, previous_source):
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
    previous = upgrade(root, previous_source, exe, tags, flags) if previous_source else None
    exercise(root, exe, installed=True, previous=previous)
    require(inventory(guest) == expected, "installed guest changed")


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, terminate)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--core", required=True, type=Path)
    parser.add_argument("--payload")
    parser.add_argument("--shipping", type=Path)
    parser.add_argument("--previous-source", type=Path, default=os.getenv("PW_QUAL_PREVIOUS_SOURCE"))
    args = parser.parse_args()
    with TemporaryDirectory(prefix="pw-installed-") as directory:
        run(Path(directory).resolve(), args.core.resolve(strict=True),
            Path(args.payload).resolve(strict=True) if args.payload else None,
            args.shipping.resolve(strict=True) if args.shipping else None,
            args.previous_source.resolve(strict=True) if args.previous_source else None)
