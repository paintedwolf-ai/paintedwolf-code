"""Bind native probes to final package bytes and the actual installed executable images."""
from __future__ import annotations

import base64
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import platform
import posixpath
import selectors
import signal
import stat
import struct
import subprocess
import tempfile
import time

from ..payload import load as load_payload
from ..payload_inventory import Executable, PackageManifest
from ..support_matrix import architectures, machines
from .. import installed_evidence as evidence
from ..payload_inventory import PAYLOAD_KEYS
from ..installed_cases.native_package.payload import (
    SETUID_LAUNCHER as RELATIVE_SETUID_LAUNCHER,
    inspect,
    stable,
    verify,
)

PAYLOAD = load_payload()
ROLES = {PAYLOAD["application"], *PAYLOAD["runtime_attestation_helpers"]}
SETUID_LAUNCHER = Path("/") / RELATIVE_SETUID_LAUNCHER
MANIFEST_LIMIT = 16 << 20
# The order binds captured pipes to their retained log files.
PROCESS_STREAMS = ("stdout", "stderr")


def run_bounded(arguments: list[str], *, limit: int, timeout: float,
                env: dict[str, str] | None = None) -> bytes:
    """Run a command with both a stdout byte limit and a wall-clock timeout."""
    process = subprocess.Popen(
        arguments, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL, env=env, start_new_session=True,
    )
    assert process.stdout is not None
    chunks = bytearray()
    deadline = time.monotonic() + timeout
    completed = False
    try:
        os.set_blocking(process.stdout.fileno(), False)
        with selectors.DefaultSelector() as selector:
            selector.register(process.stdout, selectors.EVENT_READ)
            while selector.get_map():
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError(f"command timed out after {timeout}s")
                events = selector.select(timeout=remaining)
                if not events:
                    raise TimeoutError(f"command timed out after {timeout}s")
                for key, _ in events:
                    try:
                        block = os.read(key.fileobj.fileno(), min(65536, limit + 1 - len(chunks)))
                    except BlockingIOError:
                        continue
                    if not block:
                        selector.unregister(key.fileobj)
                        continue
                    chunks.extend(block)
                    if len(chunks) > limit:
                        raise ValueError(f"command output exceeded {limit} bytes")
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError(f"command timed out after {timeout}s")
        try:
            rc = process.wait(timeout=remaining)
        except subprocess.TimeoutExpired as exc:
            raise TimeoutError(f"command timed out after {timeout}s") from exc
        completed = True
    finally:
        if not completed:
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            except OSError:
                process.kill()
            process.wait()
        process.stdout.close()
    if rc != 0:
        raise subprocess.CalledProcessError(rc, arguments, output=bytes(chunks))
    return bytes(chunks)


def file_identity(path: Path) -> dict:
    descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(descriptor, "rb") as stream:
        before = os.fstat(stream.fileno())
        if not stat.S_ISREG(before.st_mode):
            raise ValueError("installed runtime requires a regular file")
        digest = hashlib.sha256()
        header = stream.read(64)
        digest.update(header)
        for block in iter(lambda: stream.read(1 << 20), b""):
            digest.update(block)
        if stable(before) != stable(os.fstat(stream.fileno())) or stable(before) != stable(path.lstat()):
            raise ValueError("installed runtime file changed during inspection")
    return {"sha256": digest.hexdigest(), "bytes": before.st_size, "mode": stat.S_IMODE(before.st_mode),
            "device": before.st_dev, "inode": before.st_ino, "header": header}


def elf(path: Path, architecture: str, *, setuid: bool = False) -> dict:
    observed = file_identity(path)
    machine = architectures()[architecture]["elf_machine"]
    header = observed.pop("header")
    if setuid:
        info = path.lstat()
        valid_mode = (path == SETUID_LAUNCHER and observed["mode"] == 0o4755
                      and (info.st_dev, info.st_ino, stat.S_IMODE(info.st_mode), info.st_uid, info.st_gid)
                      == (observed["device"], observed["inode"], 0o4755, 0, 0))
    else:
        valid_mode = observed["mode"] & 0o111 != 0 and observed["mode"] & 0o7000 == 0
    if (len(header) < 64 or header[:6] != b"\x7fELF\x02\x01"
            or struct.unpack_from("<H", header, 16)[0] not in (2, 3)
            or struct.unpack_from("<H", header, 18)[0] != machine
            or not valid_mode):
        raise ValueError("installed runtime image is not an ordinary executable for this native CPU")
    return observed


def manifest_payload(payload: object, root: Path, observed: dict[Path, dict]) -> None:
    if not isinstance(payload, list) or not payload:
        raise ValueError("installed manifest differs from the selected native layout")
    entries = {}
    for raw in payload:
        entry = evidence.object_fields(raw, PAYLOAD_KEYS)
        name = entry["path"]
        rel = PurePosixPath(name) if isinstance(name, str) else None
        if (rel is None or not name or name in {".", "manifest.json"} or rel.is_absolute()
                or str(rel) != name or ".." in rel.parts or name in entries):
            raise ValueError("installed manifest payload has a duplicate, foreign or invalid path")
        mode, kind = entry["mode"], entry["kind"]
        if type(mode) is not int or not 0 <= mode <= 0o777 or (kind != "symlink" and mode & 0o022):
            raise ValueError("installed manifest payload has an unsafe mode")
        if kind == "file":
            if (not isinstance(entry["sha256"], str) or not evidence.SHA256.fullmatch(entry["sha256"])
                    or type(entry["size"]) is not int or entry["size"] < 0 or entry["target"] is not None):
                raise ValueError("installed manifest payload file is malformed")
        elif kind == "directory":
            if entry["sha256"] is not None or entry["size"] is not None or entry["target"] is not None or mode & 0o500 != 0o500:
                raise ValueError("installed manifest payload directory is malformed")
        elif kind == "symlink":
            target = entry["target"]
            resolved = posixpath.normpath(posixpath.join(posixpath.dirname(name), target)) if isinstance(target, str) and target else ".."
            if (mode != 0o777 or entry["sha256"] is not None or entry["size"] is not None
                    or target.startswith("/") or resolved == ".." or resolved.startswith("../")):
                raise ValueError("installed manifest payload link is malformed")
        else:
            raise ValueError("installed manifest payload has an unknown kind")
        entries[name] = entry
    for image, identity in observed.items():
        if not image.is_relative_to(root):
            continue
        entry = entries.get(image.relative_to(root).as_posix())
        if (entry is None or entry["kind"] != "file" or entry["mode"] & 0o111 == 0
                or (entry["sha256"], entry["size"]) != (identity["sha256"], identity["bytes"])):
            raise ValueError("installed manifest executable differs from its payload inventory")


def manifest(root: Path, architecture: str) -> dict:
    path = root / "manifest.json"
    if path.is_symlink() or path.stat().st_size > MANIFEST_LIMIT:
        raise ValueError("installed manifest is not a bounded physical file")
    raw_manifest = json.loads(path.read_text())
    version = raw_manifest.get("format_version") if isinstance(raw_manifest, dict) else None
    if type(version) is not int or version != 2:
        raise ValueError("installed manifest differs from the selected native layout")
    fields = PackageManifest.__required_keys__
    record = evidence.object_fields(raw_manifest, fields)
    if (record["package"] != "painted-wolf-code"
            or record["install_root"] != str(root) or not isinstance(record["version"], str) or not record["version"]
            or record["architecture"] != {"amd64": "x86_64", "arm64": "aarch64"}[architecture]
            or not isinstance(record["executables"], list) or not record["executables"]):
        raise ValueError("installed manifest differs from the selected native layout")
    observed = {}
    roles = {root / "bin" / role for role in ROLES}
    entry_points = {Path("/usr/bin") / role for role in ("painted-wolf-code", "pw", "pw-logs")}
    for raw in record["executables"]:
        item = evidence.object_fields(raw, Executable.__required_keys__)
        image = Path(item["path"])
        allowed = (image.is_relative_to(root)
                   or root == Path("/opt/painted-wolf-code") and (image in entry_points or image == SETUID_LAUNCHER))
        if (not image.is_absolute() or str(image) != item["path"] or not allowed or image in observed
                or ".." in image.parts or type(item["size"]) is not int or item["size"] < 0):
            raise ValueError("installed manifest has a duplicate, foreign or invalid image")
        if image in roles or image == SETUID_LAUNCHER:
            identity = elf(image, architecture, setuid=image == SETUID_LAUNCHER)
        else:
            identity = file_identity(image)
            header = identity.pop("header")
            if header.startswith(b"\x7fELF"):
                identity = elf(image, architecture)
            elif not header.startswith(b"#!") or identity["mode"] & 0o111 == 0 or identity["mode"] & 0o7000:
                raise ValueError("installed manifest executable has an unsupported format")
        if (identity["sha256"], identity["bytes"]) != (item["sha256"], item["size"]):
            raise ValueError("installed executable differs from its sealed manifest")
        observed[image] = identity
    if not roles <= observed.keys():
        raise ValueError("installed manifest omits a required native helper")
    manifest_payload(record["payload"], root, observed)
    return {"version": record["version"], "images": {str(path): value for path, value in observed.items()}}


def nix_command(program: Path, *arguments):
    if not program.is_absolute() or program.is_symlink():
        raise ValueError("Nix verification requires an explicit physical client")
    with tempfile.TemporaryDirectory(prefix="paintedwolf-installed-nix-") as config:
        result = subprocess.run([str(program), "--extra-experimental-features", "nix-command",
            "--option", "substituters", "", "--option", "extra-substituters", "",
            "--option", "builders", "", "--store", "daemon", *arguments],
            env={"HOME": config, "NIX_CONF_DIR": config, "NIX_USER_CONF_FILES": "/dev/null", "LC_ALL": "C"},
            capture_output=True, timeout=120)
    if result.returncode != 0:
        raise ValueError("actual Nix output verification failed")
    if len(result.stdout) > 16 << 20:
        raise ValueError("Nix verification output exceeds its bound")
    return result.stdout


def bind(final: dict, source: str, artifact_id: str, file_root: Path, install_root: Path,
         nix_program: Path | None = None) -> dict:
    artifacts = evidence.artifacts(final, evidence.source(source))
    if artifact_id not in artifacts:
        raise ValueError("installed runtime does not identify a final artifact")
    artifact = artifacts[artifact_id]
    native = machines().get(platform.machine())
    if platform.system() != "Linux" or native is None or artifact["architecture"] != native["id"]:
        raise ValueError("actual installed execution requires its matching native Linux CPU")
    root = install_root.resolve(strict=True)
    if root != install_root or not root.is_absolute():
        raise ValueError("installed runtime requires its physical installation root")
    identity = artifact["identity"]
    if identity["kind"] == "file":
        if root != Path("/opt/painted-wolf-code"):
            raise ValueError("native packages require their actual installed /opt layout")
        entries = inspect(file_root / artifact_id, artifact["installation"], identity["sha256"])
        required = {str((root / "bin" / role).relative_to("/")) for role in ROLES}
        required.add(str((root / "manifest.json").relative_to("/")))
        required.add(RELATIVE_SETUID_LAUNCHER)
        if not required <= entries.keys():
            raise ValueError("final package omits the installed manifest or a required helper")
        payload = verify(entries)
    else:
        output = Path(identity["store_path"])
        if root != output / "lib/painted-wolf-code" or nix_program is None:
            raise ValueError("Nix execution requires its exact final output and explicit client")
        client = elf(nix_program, native["id"])
        nix_command(nix_program, "store", "verify", "--recursive", "--no-trust", str(output))
        rows = json.loads(nix_command(nix_program, "path-info", "--json", "--json-format", "1", str(output)))
        sri = "sha256-" + base64.b64encode(bytes.fromhex(identity["sha256"])).decode()
        if not isinstance(rows, dict) or set(rows) != {str(output)} or rows[str(output)].get("narHash") != sri:
            raise ValueError("actual installed output differs from the selected final NAR")
        if elf(nix_program, native["id"]) != client:
            raise ValueError("Nix client changed while verifying the installed output")
        payload = {"status": "passed", "store_path": str(output), "nar_hash": sri,
                   "nix_client": {"path": str(nix_program), **client},
                   "content_verified": True, "publisher_or_custody_authority": False}
    images = manifest(root, native["id"])
    if identity["kind"] == "file" and any(str(Path(path).relative_to("/")) not in entries for path in images["images"]):
        raise ValueError("installed manifest names an executable outside the selected final package")
    if identity["kind"] == "file":
        # Native packages launch through the setuid desktop entry (packaging/linux/dev.paintedwolf.code.desktop).
        # Fail closed if the sealed manifest omits pw-launch rather than falling back to bin/painted-wolf-code.
        launcher = SETUID_LAUNCHER
        if str(launcher) not in images["images"]:
            raise ValueError("final package manifest omits its public setuid application launcher")
        launcher_image = images["images"][str(launcher)]
    else:
        launcher = output / "bin/painted-wolf-code"
        launcher_image = file_identity(launcher)
        header = launcher_image.pop("header")
        if launcher_image["mode"] & 0o111 == 0 or launcher_image["mode"] & 0o7000 or not header.startswith((b"#!", b"\x7fELF")):
            raise ValueError("final Nix output has no ordinary public application launcher")
    return {"format_version": 1, "source_commit": source, "artifact": artifact,
            "install_root": str(root), "payload": payload, "launcher": {"path": str(launcher), **launcher_image}, **images}


def unchanged(binding: dict, role: str) -> Path:
    if role not in ROLES:
        raise ValueError("native probe requested an unknown executable role")
    path = Path(binding["install_root"]) / "bin" / role
    if elf(path, binding["artifact"]["architecture"]) != binding["images"][str(path)]:
        raise ValueError("installed executable changed since its final artifact was verified")
    return path
