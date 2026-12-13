"""Read the admitted producer receipt in the native installer's root-owned contract."""
import json
import os
from pathlib import Path
import stat

from ...campaign.nix_source_build import SYSTEMS
from ..records import CaseFailed, CaseUnavailable

CONTRACT = Path("/var/lib/paintedwolf-installed-rehearsal/contract.json")


def observation(binding):
    try:
        directory = CONTRACT.parent.lstat()
        if (CONTRACT.parent.resolve(strict=True) != CONTRACT.parent or not stat.S_ISDIR(directory.st_mode)
                or directory.st_uid != 0 or directory.st_mode & 0o022):
            raise CaseFailed("Nix source-build contract directory is not administrator controlled")
        descriptor = os.open(CONTRACT, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except FileNotFoundError as error:
        raise CaseUnavailable("native installation has no admitted Nix source-build producer receipt") from error
    with os.fdopen(descriptor, "rb") as stream:
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o222 or not 0 < info.st_size <= 1 << 20:
            raise CaseFailed("Nix source-build contract is not a bounded immutable administrator file")
        raw = stream.read((1 << 20) + 1)
        if len(raw) != info.st_size:
            raise CaseFailed("Nix source-build contract changed during read")
    return binding_observation(binding, json.loads(raw))


def binding_observation(binding, contract):
    selected = contract["candidate_selection"]
    proof = selected.get("nix_source_build")
    if proof is None:
        raise CaseUnavailable("native installation has no admitted Nix source-build producer receipt")
    native = selected["provenance"]
    artifact = binding["artifact"]
    if (contract["source_commit"] != binding["source_commit"] or contract["artifact_id"] != artifact["id"]
            or contract["execution_nonce"] != binding["execution_nonce"]
            or selected["partial"] is not False or selected["source"]["source_commit"] != proof["source_commit"]
            or selected["source"]["source_tree"] != proof["source_tree"] or proof["source_commit"] != binding["source_commit"]
            or proof["system"] != SYSTEMS[artifact["architecture"]] or proof["run_id"] != native["run_id"]
            or not 1 <= proof["run_attempt"] <= native["run_attempt"] or proof["native_artifact_id"] != native["artifact_id"]):
        raise CaseFailed("Nix source build differs from the selected installed native package campaign")
    return proof
