"""Bind the native producer's no-product-cache build to its exported Nix closure."""
import hashlib
import json
from pathlib import Path
import re

from scripts.release_preparation import content_digest, read_stamp
from .artifact_bundle import download, Limits
from .provenance import MissingArtifact, artifact_for_run

SYSTEMS = {"amd64": "x86_64-linux", "arm64": "aarch64-linux"}
SETTINGS = {"substituters": ["https://cache.nixos.org/"], "builders": "", "require_sigs": True}
STORE = re.compile(r"/nix/store/[0-9abcdfghijklmnpqrsvwxyz]{32}-[A-Za-z0-9+._?=-]+")
LIMITS = Limits(max_files=2, max_file=4 << 20, max_bytes=5 << 20)


def admit(root: Path, source, tree, system, version):
    stamp = read_stamp(root / "preparation.json")
    if ((stamp["name"], stamp["kind"], stamp["source_commit"], stamp["source_tree"]) !=
            ("prepared-nix-" + system, "nix-closure", source, tree) or
            content_digest(stamp["files"]) != stamp["digest"]):
        raise ValueError("Nix closure stamp differs from the selected native source")
    rows = {row["path"]: row for row in stamp["files"]}
    if len(rows) != len(stamp["files"]):
        raise ValueError("Nix closure stamp repeats an inventory path")
    proof = root / "source-build.json"
    if not proof.exists() and proof.name not in rows:
        return None  # Older complete preparations have no cache policy observation.
    raw = proof.read_bytes()
    if len(raw) > 8192 or rows.get(proof.name) != {
            "path": proof.name, "bytes": len(raw), "sha256": hashlib.sha256(raw).hexdigest()}:
        raise ValueError("Nix source build proof differs from the stamped closure")
    record = json.loads(raw)
    fields = {"format_version", "source_commit", "source_tree", "system", "settings",
              "output_preexisting", "local_build_log", "output", "derivation", "run_id", "run_attempt"}
    if (not isinstance(record, dict) or set(record) != fields or type(record["format_version"]) is not int
            or any(type(record[k]) is not int or record[k] < 1 for k in ("run_id", "run_attempt"))
            or record["format_version"] != 1 or record["source_commit"] != source or record["source_tree"] != tree
            or record["system"] != system or record["settings"] != SETTINGS or record["settings"]["require_sigs"] is not True
            or record["output_preexisting"] is not False or record["local_build_log"] is not True
            or not isinstance(record["output"], str) or not STORE.fullmatch(record["output"])
            or not isinstance(record["derivation"], str) or not STORE.fullmatch(record["derivation"])
            or Path(record["derivation"]).name[33:] != "painted-wolf-code-" + version + ".drv"
            or Path(record["output"]).name[33:] != "painted-wolf-code-" + version):
        raise ValueError("Nix source build proof lacks its native local realization or permitted cache settings")
    output = (record["output"] + "\n").encode()
    if rows.get("outputs.txt") != {"path": "outputs.txt", "bytes": len(output), "sha256": hashlib.sha256(output).hexdigest()}:
        raise ValueError("Nix source build output differs from the exported closure root")
    return {**record, "closure_digest": stamp["digest"]}


def select(api, native, source, architecture, directory):
    repository, run_id = native["repository"], native["run_id"]
    head = api(f"repos/{repository}/actions/runs/{run_id}")["head_sha"]
    system = SYSTEMS[architecture]
    try:
        artifact = artifact_for_run(api, repository, native["repository_id"], run_id, head,
                                    "preparation-stamp-prepared-nix-" + system)
    except MissingArtifact:
        return None
    download({**artifact, "repository": repository}, directory, limits=LIMITS)
    proof = admit(directory, source["source_commit"], source["source_tree"], system, source["version"])
    if proof is None:
        return None
    if proof["run_id"] != run_id or proof["run_attempt"] > native["run_attempt"]:
        raise ValueError("Nix source build belongs to another producer run or a later attempt")
    return {**proof, "native_artifact_id": native["artifact_id"], "stamp": artifact}
