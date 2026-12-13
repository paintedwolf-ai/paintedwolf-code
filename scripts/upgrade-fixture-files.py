#!/usr/bin/env python3
"""Materialize a retained installation from a versioned fixture."""

import argparse
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import shutil
import subprocess
import sys
import tempfile
import zipfile

from release_semver import compare, parse


def digest(path):
    value = hashlib.sha256()
    with path.open("rb") as source:
        for block in iter(lambda: source.read(1024 * 1024), b""):
            value.update(block)
    return value.hexdigest()


def relative_path(name):
    if not isinstance(name, str) or not name or "\\" in name or ":" in name or "\0" in name:
        raise ValueError("invalid fixture archive path")
    path = PurePosixPath(name)
    if path.is_absolute() or ".." in path.parts or str(path) != name or name == ".":
        raise ValueError("invalid fixture archive path")
    return path


def checked_archive(fixture):
    if (fixture / "MANIFEST.json").is_symlink():
        raise ValueError("fixture manifest must be a regular file")
    metadata = json.loads((fixture / "MANIFEST.json").read_text())
    for name, key in (("backup.zip", "backup_sha256"), ("store.db", "store_sha256"),
                      ("SEMANTICS.json", "semantics_sha256")):
        if (fixture / name).is_symlink() or digest(fixture / name) != metadata[key]:
            raise ValueError("release fixture checksum differs: " + name)
    with zipfile.ZipFile(fixture / "backup.zip") as archive:
        names = archive.namelist()
        if len(set(names)) != len(names):
            raise ValueError("duplicate fixture archive entry")
        manifest = json.loads(archive.read("manifest.json"))
        identity = {"revision": manifest["schema_user_version"], "shape": manifest["schema_shape_digest"]}
        if identity != metadata["schema_identity"] or identity["revision"] != metadata["schema_version"]:
            raise ValueError("fixture archive schema identity differs")
        if (manifest["app_version"] != metadata["app_version"]
                or type(manifest["format_version"]) is not int or manifest["format_version"] not in {1, 2, 3}):
            raise ValueError("fixture archive provenance or format differs")
        entries = {}
        for item in manifest["files"]:
            path = relative_path(item["rel_path"])
            name = str(path)
            if name in entries or name == "manifest.json":
                raise ValueError("duplicate fixture manifest entry")
            if (item["kind"] not in {"file", "symlink"} or type(item["mode"]) is not int
                    or not 0 <= item["mode"] <= 0o777 or type(item["size"]) is not int or item["size"] < 0):
                raise ValueError("invalid fixture file kind or mode")
            entries[name] = item
            info = archive.getinfo(name)
            if info.file_size != item["size"]:
                raise ValueError("fixture archive size differs: " + name)
            value = hashlib.sha256()
            with archive.open(info) as source:
                for block in iter(lambda: source.read(1024 * 1024), b""):
                    value.update(block)
            if value.hexdigest() != item["sha256"]:
                raise ValueError("fixture archive checksum differs: " + name)
        if set(names) != {"manifest.json", *entries} or entries.get("store.db", {}).get("kind") != "file":
            raise ValueError("fixture archive inventory differs")
        if "app-state-v1" in entries:
            raise ValueError("fixture preferences root must be a directory")
        for name in entries:
            if any(str(parent) in entries for parent in PurePosixPath(name).parents):
                raise ValueError("fixture archive writes through another entry")
        for root in manifest.get("retained_branch_trees", []):
            path = relative_path(root)
            if path.parts[0] != "worker-branches" or any(str(parent) in entries for parent in (path, *path.parents)):
                raise ValueError("invalid retained branch tree")
        preferences = fixture / "app-state-v1"
        if not preferences.is_dir() or preferences.is_symlink():
            raise ValueError("fixture application preferences missing or unsafe")
        for path in preferences.rglob("*"):
            if path.is_symlink():
                raise ValueError("fixture application preferences contain a symlink")
            if path.is_file():
                name = path.relative_to(fixture).as_posix()
                item = entries.get(name)
                if item is None or item["kind"] != "file" or digest(path) != item["sha256"]:
                    raise ValueError("fixture application preferences differ from the archive")
        return metadata, manifest


def materialize(fixture, destination):
    _, manifest = checked_archive(fixture)
    destination = destination.resolve()
    if destination.exists() and any(destination.iterdir()):
        raise ValueError("fixture destination must be empty")
    destination.mkdir(parents=True, exist_ok=True)
    with zipfile.ZipFile(fixture / "backup.zip") as archive:
        for root in manifest.get("retained_branch_trees", []):
            destination.joinpath(*relative_path(root).parts).mkdir(parents=True, exist_ok=True)
        for item in manifest["files"]:
            relative = relative_path(item["rel_path"])
            target = destination.joinpath(*relative.parts)
            target.parent.mkdir(parents=True, exist_ok=True)
            with archive.open(str(relative)) as source:
                if item["kind"] == "symlink":
                    os.symlink(source.read().decode(), target)
                else:
                    with target.open("xb") as output:
                        shutil.copyfileobj(source, output, 1024 * 1024)
                    target.chmod(item["mode"])
    shutil.copyfile(fixture / "store.db", destination / "store.db")
    shutil.copytree(fixture / "app-state-v1", destination / "app-state-v1", dirs_exist_ok=True)


def check_inventory(root, version):
    if root.is_symlink() or not root.is_dir():
        raise ValueError("unsafe or missing corpus inventory")
    selected = parse(version)
    for entry in sorted(root.iterdir()):
        try:
            candidate_version = parse(entry.name)
        except ValueError:
            continue
        if entry.is_symlink() or not entry.is_dir():
            raise ValueError("versioned corpus must be a regular directory: " + str(entry))
        if compare(candidate_version, selected) > 0:
            raise ValueError("future-version corpus must be prepared after VERSION selects it: " + entry.name)


def require_recorded_schema(metadata, baselines):
    if metadata["schema_identity"] not in (
            {"revision": entry["revision"], "shape": entry["shape"]} for entry in baselines):
        raise ValueError("corpus schema has no retained baseline: " + metadata["app_version"])


def released_corpus(root, versions, source_root=None, baselines=None):
    if not isinstance(versions, list) or any(not isinstance(version, str) for version in versions):
        raise ValueError("published corpus inventory must be a list of versions")
    for version in versions:
        if compare(parse(version), parse("1.0.0")) < 0:
            raise ValueError("published corpus inventory must start at 1.0.0")
        fixture = root / version
        if fixture.is_symlink() or not fixture.is_dir():
            raise ValueError("published release corpus is missing or unsafe: " + version)
        metadata, _ = checked_archive(fixture)
        if metadata["app_version"] != version:
            raise ValueError("published corpus version differs: " + version)
        if baselines is not None:
            require_recorded_schema(metadata, baselines)
        if source_root is not None:
            rel = "lycaon/testdata/upgrade-corpus/" + version
            tag = "refs/tags/v" + version
            def git(*arguments):
                return subprocess.check_output(["git", "-C", str(source_root), *arguments])
            paths = git("ls-tree", "-r", "--name-only", "-z", tag, "--", rel + "/").decode().split("\0")
            expected = {name for name in paths if name}
            actual = set()
            for file in fixture.rglob("*"):
                if file.is_symlink():
                    raise ValueError("published corpus contains a symlink: " + str(file))
                if file.is_file():
                    actual.add(file.relative_to(source_root).as_posix())
            if not expected or expected != actual:
                raise ValueError("published corpus inventory differs from its release: " + version)
            for name in sorted(expected):
                if (source_root / name).read_bytes() != git("show", tag + ":" + name):
                    raise ValueError("published corpus bytes differ from its release: " + name)


def selected_fixture(root, version, *, source):
    check_inventory(root, version)
    fixture = root / version
    if source:
        editable = root / "candidate"
        try:
            editable.lstat()
        except FileNotFoundError:
            pass
        else:
            fixture = editable
    if fixture.is_symlink() or not fixture.is_dir():
        raise ValueError("missing or unsafe corpus fixture: " + str(fixture))
    return fixture


def candidate_static(fixture, version, schema_lock=None):
    metadata, _ = checked_archive(fixture)
    project = fixture / "project-root"
    if not project.is_dir() or project.is_symlink():
        raise ValueError("candidate fixture project root missing or unsafe")
    if metadata["app_version"] != version:
        raise ValueError("fixture app version differs from candidate")
    if schema_lock is not None:
        expected = json.loads(schema_lock.read_text())["schema_version"]
        if metadata["schema_version"] != expected:
            raise ValueError("candidate corpus schema revision differs from source")
    return metadata


def candidate(fixture, sidecar, version):
    metadata = candidate_static(fixture, version)
    def diagnostic(*arguments):
        return json.loads(subprocess.check_output([str(sidecar), "diagnostics", *map(str, arguments)], text=True))
    baseline = diagnostic("schema-baseline")
    if metadata["schema_identity"] != baseline:
        raise ValueError("candidate corpus schema is stale; refresh the unreleased fixture before release")
    # Materialization replaces the archived database, so both copies need validation.
    with tempfile.TemporaryDirectory(prefix="upgrade-corpus-validate-") as temporary:
        standalone = Path(temporary) / "standalone.db"
        shutil.copyfile(fixture / "store.db", standalone)
        if not diagnostic("store-baseline", standalone)["compatible"]:
            raise ValueError("candidate fixture store does not match its claimed schema")
        store = Path(temporary) / "archive.db"
        with zipfile.ZipFile(fixture / "backup.zip") as archive, store.open("wb") as target:
            with archive.open("store.db") as source:
                shutil.copyfileobj(source, target, 1024 * 1024)
        if not diagnostic("store-baseline", store)["compatible"]:
            raise ValueError("candidate archive store does not match its claimed schema")
    print("candidate corpus identity and integrity verified: " + str(fixture))


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    materializer = commands.add_parser("materialize")
    materializer.add_argument("fixture", type=Path)
    materializer.add_argument("destination", type=Path)
    for operation in ("source", "release", "source-static", "release-static"):
        validator = commands.add_parser(operation)
        validator.add_argument("--inventory-root", type=Path, required=True)
        validator.add_argument("--version", required=True)
        if operation in ("source", "release"):
            validator.add_argument("--sidecar", type=Path, required=True)
        else:
            validator.add_argument("--schema-lock", type=Path, required=True)
        if operation == "release-static":
            validator.add_argument("--published-versions", default="[]")
    inventory = commands.add_parser("inventory")
    inventory.add_argument("root", type=Path)
    inventory.add_argument("--version", required=True)
    args = parser.parse_args(argv)
    if args.command == "materialize":
        return materialize(args.fixture, args.destination)
    if args.command == "inventory":
        return check_inventory(args.root, args.version)
    fixture = selected_fixture(args.inventory_root, args.version, source=args.command in ("source", "source-static"))
    if args.command in ("source", "release"):
        return candidate(fixture, args.sidecar, args.version)
    metadata = candidate_static(fixture, args.version, args.schema_lock)
    if args.command == "source-static":
        print(json.dumps({"fixture": str(fixture), "schema_identity": metadata["schema_identity"]}))
        return
    source_root = args.inventory_root.parents[2]
    baselines = json.loads((source_root / "lycaon/internal/db/released-baselines.json").read_text())
    require_recorded_schema(metadata, baselines)
    released_corpus(args.inventory_root, json.loads(args.published_versions), source_root, baselines)


if __name__ == "__main__":
    try:
        main()
    except (ValueError, KeyError, TypeError, OSError, zipfile.BadZipFile, subprocess.CalledProcessError) as error:
        sys.exit("error: " + str(error))
