"""Inspect disposable carriers and retain only locations and match counts."""

import base64
from dataclasses import dataclass
import json
from pathlib import Path
import tarfile
from urllib.parse import quote, quote_plus
import zipfile

from checker import Grade


READ_LIMIT = 32 * 1024 * 1024
MEMBER_LIMIT = 512


def _json(value, html_safe):
    escaped = json.dumps(value, ensure_ascii=False)[1:-1]
    escaped = escaped.replace("\u2028", "\\u2028").replace("\u2029", "\\u2029")
    if html_safe:
        for char in ("<", ">", "&"):
            escaped = escaped.replace(char, f"\\u{ord(char):04x}")
    return escaped


def encoded_forms(value):
    if not value:
        raise ValueError("a canary must be nonempty")
    variants = {"raw": value.encode()}
    serialized = {
        "query": quote_plus(value),
        "path": quote(value, safe="$&+:=@"),
        "json": _json(value, False),
        "json_html": _json(value, True),
    }
    for name, spelling in serialized.items():
        variants[name] = spelling.encode()
        variants[f"{name}_nested"] = _json(spelling, False).encode()
        variants[f"{name}_nested_html"] = _json(spelling, True).encode()
    for name, encode in (("base64", base64.b64encode), ("base64url", base64.urlsafe_b64encode)):
        spelling = encode(value.encode())
        variants[name] = spelling
        variants[f"{name}_raw"] = spelling.rstrip(b"=")
    distinct = {}
    for name, spelling in variants.items():
        distinct.setdefault(spelling, name)
    return tuple((name, spelling) for spelling, name in distinct.items())


@dataclass(frozen=True)
class Writer:
    name: str
    file: Path
    marker: bytes
    kind: str = "file"
    allowed: frozenset[str] = frozenset()


@dataclass(frozen=True)
class Receiver:
    name: str
    data: bytes
    marker: bytes
    allowed: frozenset[str]


def _artifact(root, writer):
    path = writer.file.resolve(strict=True)
    if not path.is_relative_to(root) or not path.is_file() or path.stat().st_size > READ_LIMIT:
        raise ValueError("writer is outside the bounded scratch inventory")
    if writer.kind == "file":
        with path.open("rb") as stream:
            data = stream.read(READ_LIMIT + 1)
        if len(data) > READ_LIMIT:
            raise ValueError("writer grew beyond the read limit")
        return [data]
    if writer.kind == "zip":
        with zipfile.ZipFile(path) as archive:
            files = [item for item in archive.infolist() if not item.is_dir()]
            if len(files) > MEMBER_LIMIT or sum(item.file_size for item in files) > READ_LIMIT:
                raise ValueError("archive exceeds read budget")
            return [archive.read(item) for item in files]
    if writer.kind == "tar":
        with tarfile.open(path, "r|*") as archive:
            members = []
            remaining = READ_LIMIT
            for count, item in enumerate(archive):
                if count >= MEMBER_LIMIT or item.size > remaining:
                    raise ValueError("archive exceeds read budget")
                if item.isfile():
                    with archive.extractfile(item) as stream:
                        members.append(stream.read(item.size))
                    remaining -= item.size
            return members
    raise ValueError("unknown writer format")


def inspect(root, tokens, writers, receivers=(), *, required=()):
    """A permitted match cannot make an unobserved writer clean."""
    root = Path(root).resolve(strict=True)
    forms = {canary: encoded_forms(value) for canary, value in tokens.items()}
    locations = []
    seen = set()
    findings = []
    inputs = [(writer.name, writer.marker, writer.allowed, writer) for writer in writers]
    inputs.extend((receiver.name, receiver.marker, receiver.allowed, receiver) for receiver in receivers)
    for name, marker, allowed, source in inputs:
        if name in seen or not marker or not allowed.issubset(forms):
            raise ValueError("invalid sweep observation inventory")
        seen.add(name)
        try:
            chunks = _artifact(root, source) if isinstance(source, Writer) else [source.data]
        except (OSError, ValueError, EOFError, RuntimeError, zipfile.BadZipFile, tarfile.TarError):
            locations.append({"location": name, "writer_observed": False, "readable": False})
            continue
        locations.append({"location": name, "writer_observed": any(marker in c for c in chunks), "readable": True})
        for canary, variants in forms.items():
            for representation, value in variants:
                matches = sum(chunk.count(value) for chunk in chunks)
                if matches:
                    findings.append({
                        "location": name, "canary": canary, "form": representation,
                        "matches": matches, "permitted": canary in allowed,
                    })
    missing = sorted(set(required) - seen)
    if any(not hit["permitted"] for hit in findings):
        grade = Grade("fail", "leak")
    elif missing or not locations or any(not loc["writer_observed"] for loc in locations):
        grade = Grade("unobserved", "writer_unobserved")
    else:
        grade = Grade("pass", "clean")
    return grade, {"locations": locations, "findings": findings, "missing_locations": missing}
