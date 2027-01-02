"""Canonical inventory identities, immutable storage, and pending activation markers."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import tempfile
from typing import TypedDict

OPERATIONS = {"publish", "recover", "rotate", "withdraw"}
FIELDS = {"format_version", "generation", "activation_sha256", "expected", "operation",
          "storage_prefix", "base_url", "phase"}
ACTIVATION_STATES = {"pending", "completed"}


class PublicationRequest(TypedDict):
    manifest: dict
    directory: Path
    catalog: Path
    storage_prefix: str
    base_url: str
    expected: str | None
    operation: str
    phase: str


def publication_parser(description):
    parser = argparse.ArgumentParser(description=description)
    for name in ["directory", "store", "catalog"]:
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--expected-generation")
    parser.add_argument("--rehearsal", action="store_true")
    parser.add_argument("--operation", choices=sorted(OPERATIONS), default="publish")
    return parser


def client_configuration_path(generation: str) -> str:
    return f"generations/{generation}/client.conf"


def encoded(value):
    return (json.dumps(value, sort_keys=True, indent=2) + "\n").encode()


def immutable(path: Path, data: bytes):
    path.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as staging:
        staging.write(data)
        staging.flush()
        os.fsync(staging.fileno())
        staged = Path(staging.name)
    try:
        try:
            os.link(staged, path)
        except FileExistsError:
            if path.is_symlink() or path.read_bytes() != data:
                raise ValueError("immutable repository object collision")
    finally:
        staged.unlink()


def replace(path: Path, data: bytes):
    path.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as staging:
        staging.write(data)
        staging.flush()
        os.fsync(staging.fileno())
        staged = Path(staging.name)
    os.replace(staged, path)


def validate_pending_marker(pending, storage_prefix, base_url):
    if (not isinstance(pending, dict) or set(pending) != {"format_version", "state", "plan"}
            or type(pending["format_version"]) is not int or pending["format_version"] != 1
            or pending["state"] not in ACTIVATION_STATES
            or not isinstance(pending["plan"], dict) or set(pending["plan"]) != FIELDS):
        raise ValueError("repository pending activation has an unsupported shape")
    previous = pending["plan"]
    if (type(previous["format_version"]) is not int or previous["format_version"] != 1
            or previous["phase"] != "activate" or previous["operation"] not in OPERATIONS
            or any(not isinstance(previous[field], str) or not re.fullmatch("[0-9a-f]{64}", previous[field])
                   for field in ["generation", "activation_sha256"])
            or (previous["expected"] is not None and (not isinstance(previous["expected"], str)
                or not re.fullmatch("[0-9a-f]{64}", previous["expected"])))
            or previous["storage_prefix"] != storage_prefix or previous["base_url"] != base_url):
        raise ValueError("repository pending activation differs from the protected origin")
    return previous


def activation_plan(record, expected, storage_prefix, base_url, phase, active, pending, *, pending_withdrawn=False):
    plan = {"format_version": 1, "generation": record["generation"],
            "activation_sha256": hashlib.sha256(encoded(record)).hexdigest(), "expected": expected,
            "operation": record["operation"], "storage_prefix": storage_prefix,
            "base_url": base_url, "phase": phase}
    if pending is None:
        return plan
    previous = validate_pending_marker(pending, storage_prefix, base_url)
    if pending["state"] == "pending":
        if previous != plan:
            if pending_withdrawn:
                return plan
            if (active is not None
                    and active.get("generation") == record["generation"]
                    and expected == record["generation"]
                    and hashlib.sha256(encoded(active)).hexdigest() == previous["activation_sha256"]
                    and ("previous" not in active or active["previous"] == previous["expected"])
                    and previous == {**plan, "expected": previous["expected"]}):
                return previous
            raise ValueError("repository pending activation requires exact operation recovery")
    elif active is None or hashlib.sha256(encoded(active)).hexdigest() != previous["activation_sha256"]:
        raise ValueError("completed repository activation differs from the active authority state")
    return plan


def pending_is_withdrawn(pending, read, work: Path, storage_prefix: str) -> bool:
    """Report whether a pending activation marker names a generation that is already withdrawn."""
    return (
        isinstance(pending, dict) and pending.get("state") == "pending"
        and isinstance(pending.get("plan"), dict)
        and isinstance(pending["plan"].get("generation"), str)
        and bool(re.fullmatch("[0-9a-f]{64}", pending["plan"]["generation"]))
        and read(storage_prefix + "/withdrawn/" + pending["plan"]["generation"] + ".json", work) is not None
    )


def marker(plan, state):
    if state not in ACTIVATION_STATES:
        raise ValueError("unsupported repository activation marker state")
    return {"format_version": 1, "state": state, "plan": plan}
