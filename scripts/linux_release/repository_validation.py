"""Admit signed apt/dnf generations against their selected immutable inventory."""

from __future__ import annotations

from scripts.release_semver import release_channels
import bz2
import gzip
import hashlib
import json
import lzma
from pathlib import Path, PurePosixPath
import re
import subprocess
import xml.etree.ElementTree as ET

from .native_package_records import RepositoryObject, SignedPackage
from .support_matrix import architectures, setup_packages
from .signing import verify
from .openpgp import selection


def selected_object(directory: Path, name: str) -> Path:
    relative = PurePosixPath(name)
    if (not name or relative.is_absolute() or relative.as_posix() != name or ".." in relative.parts
            or not (directory / name).resolve().is_relative_to(directory.resolve())):
        raise ValueError("repository object path escapes its selected generation")
    path = directory / name
    if path.is_symlink() or not path.is_file():
        raise ValueError("repository object is not a regular immutable file")
    return path


def check_bytes(path: Path, expected: str, size: int):
    if not re.fullmatch(r"[0-9a-f]{64}", expected) or type(size) is not int or size < 0:
        raise ValueError("repository object identity is invalid")
    value = hashlib.sha256()
    measured = 0
    with path.open("rb") as source:
        while chunk := source.read(1 << 20):
            measured += len(chunk)
            if measured > size:
                raise ValueError("repository object exceeds its selected size")
            value.update(chunk)
    if measured != size or value.hexdigest() != expected:
        raise ValueError("repository object differs from its selected final bytes")


def apt(directory: Path, channel: str, catalog: Path, rehearsal: bool, packages: list[dict] | None = None):
    distribution = directory / "dists" / channel
    release = selected_object(distribution, "Release")
    verify("release", release, distribution / "InRelease", catalog, rehearsal)
    verify("detached", release, distribution / "Release.gpg", catalog, rehearsal)
    fields, section, checksums = {}, None, []
    for line in release.read_text().splitlines():
        if line.startswith(" "):
            if section == "SHA256":
                digest, size, name = line.split()
                checksums.append((digest, int(size), name))
        else:
            key, separator, value = line.partition(":")
            if not separator or key in fields:
                raise ValueError("ambiguous signed apt Release fields")
            fields[key] = value.strip()
            section = key
    if fields.get("Acquire-By-Hash") != "yes" or fields.get("Suite") != channel or not checksums:
        raise ValueError("apt Release lacks its selected channel or content-addressed index contract")
    package_indexes = []
    package_gz_indexes = []
    for digest, size, name in checksums:
        index = selected_object(distribution, name)
        check_bytes(index, digest, size)
        if index.name in {"Packages", "Packages.gz"}:
            check_bytes(selected_object(index.parent, "by-hash/SHA256/" + digest), digest, size)
            sha512 = hashlib.sha512(index.read_bytes()).hexdigest()
            alias = selected_object(index.parent, "by-hash/SHA512/" + sha512)
            if alias.read_bytes() != index.read_bytes():
                raise ValueError("apt SHA512 by-hash alias differs from its signed index")
            if index.name == "Packages":
                package_indexes.append(index)
            else:
                package_gz_indexes.append(index)
    if not package_indexes:
        raise ValueError("signed apt generation has no package index")
    packages_by_parent = {index.parent: index for index in package_indexes}
    for gz_index in package_gz_indexes:
        plain_index = packages_by_parent.get(gz_index.parent)
        if plain_index is None:
            raise ValueError("signed apt Packages.gz lacks a matching Packages index")
        try:
            decompressed = gzip.decompress(gz_index.read_bytes())
        except OSError as error:
            raise ValueError("signed apt Packages.gz is not valid gzip") from error
        if decompressed != plain_index.read_bytes():
            raise ValueError("signed apt Packages.gz differs from its Packages index")
    indexed = set()
    for index in package_indexes:
        for paragraph in index.read_text().strip().split("\n\n"):
            if not paragraph:
                continue
            fields = dict(line.split(": ", 1) for line in paragraph.splitlines() if line and not line[0].isspace())
            check_bytes(selected_object(directory, fields["Filename"]), fields["SHA256"], int(fields["Size"]))
            indexed.add((fields["Filename"], fields["SHA256"]))
    if packages is not None:
        expected = {(row["file"], row["sha256"]) for row in packages}
        if indexed != expected:
            raise ValueError("signed apt package index differs from its selected packages")


def rpm(directory: Path, catalog: Path, rehearsal: bool, packages: list[dict] | None = None):
    metadata = selected_object(directory, "repodata/repomd.xml")
    verify("detached", metadata, metadata.with_suffix(".xml.asc"), catalog, rehearsal)
    namespace = {"repo": "http://linux.duke.edu/metadata/repo"}
    entries = ET.fromstring(metadata.read_bytes()).findall("repo:data", namespace)
    if not entries:
        raise ValueError("signed RPM repository has no metadata objects")
    primary_files = []
    for item in entries:
        location, checksum, size = (item.find("repo:" + name, namespace) for name in ["location", "checksum", "size"])
        if location is None or checksum is None or size is None or checksum.get("type") != "sha256":
            raise ValueError("RPM metadata lacks a SHA256-bound object")
        target = selected_object(directory, location.attrib["href"])
        check_bytes(target, checksum.text, int(size.text))
        if item.get("type") == "primary":
            primary_files.append(target)
    if packages is not None:
        if len(primary_files) != 1:
            raise ValueError("signed RPM repository must have one primary metadata object")
        raw = primary_files[0].read_bytes()
        suffix = primary_files[0].suffix
        if suffix == ".gz":
            raw = gzip.decompress(raw)
        elif suffix == ".bz2":
            raw = bz2.decompress(raw)
        elif suffix == ".xz":
            raw = lzma.decompress(raw)
        elif suffix == ".zst":
            raw = subprocess.check_output(["zstd", "-dc", str(primary_files[0])], timeout=60)
        common = {"common": "http://linux.duke.edu/metadata/common"}
        indexed = set()
        for pkg in ET.fromstring(raw).findall("common:package", common):
            loc = pkg.find("common:location", common)
            cs = pkg.find("common:checksum", common)
            if loc is None or cs is None or cs.get("type") != "sha256" or not loc.get("href") or not cs.text:
                raise ValueError("signed RPM primary metadata package lacks a SHA256-bound location")
            indexed.add((loc.attrib["href"], cs.text.strip()))
        expected = {(row["file"], row["sha256"]) for row in packages}
        if indexed != expected:
            raise ValueError("signed RPM primary metadata differs from its selected packages")


def validate_manifest(receipt: dict, catalog: Path, rehearsal=False):
    if type(rehearsal) is not bool or not isinstance(receipt, dict):
        raise ValueError("repository admission requires typed mode and manifest")
    if (type(receipt.get("format_version")) is not int or receipt.get("format_version") != 1 or receipt.get("family") not in setup_packages()
            or receipt.get("channel") not in release_channels() or receipt.get("rehearsal") is not rehearsal
            or not re.fullmatch(r"[0-9a-f]{40}", receipt.get("source_commit", ""))
            or not isinstance(receipt.get("version"), str) or not receipt["version"]):
        raise ValueError("unsupported or cross-trust repository generation")
    fields = {'format_version', 'family', 'channel', 'version', 'source_commit', 'rehearsal', 'signing_generation',
              'key_fingerprint', 'inventory_sha256', 'objects', 'packages', 'publication_order', 'reader_consistency'}
    if (set(receipt) != fields or receipt['publication_order'] != 'content-before-signed-metadata'
            or receipt['reader_consistency'] != ('apt-inrelease-by-hash' if receipt['family'] == 'deb' else 'dnf-versioned-baseurl-mirrorlist')):
        raise ValueError('repository manifest has an unsupported versioned shape')
    from scripts.release_semver import parse
    parse(receipt['version'])
    signer, _ = selection(catalog, rehearsal)
    if type(receipt.get("signing_generation")) is not int or receipt.get("signing_generation") != signer["generation"] or receipt.get("key_fingerprint") != signer["fingerprint"]:
        raise ValueError("repository generation differs from the selected signing identity")
    objects = receipt.get("objects")
    if not isinstance(objects, list) or not objects:
        raise ValueError("selected repository inventory is empty")
    measured = hashlib.sha256(json.dumps(objects, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
    if receipt.get("inventory_sha256") != measured:
        raise ValueError("repository inventory differs from its selected identity")
    for row in objects:
        name = row.get("path") if isinstance(row, dict) else None
        if (not isinstance(row, dict) or set(row) != RepositoryObject.__required_keys__ or not isinstance(name, str) or not name or PurePosixPath(name).is_absolute()
                or PurePosixPath(name).as_posix() != name or ".." in PurePosixPath(name).parts
                or name == "generation.json" or type(row.get("size")) is not int or row["size"] < 0
                or not isinstance(row.get("sha256"), str) or not re.fullmatch("[a-f0-9]{64}", row["sha256"])):
            raise ValueError("repository manifest has an invalid selected object")
    names = [row["path"] for row in objects]
    if len(names) != len(set(names)):
        raise ValueError("repository inventory repeats an object")
    packages = receipt.get("packages")
    if (not isinstance(packages, list) or any(
            not isinstance(row, dict) or set(row) != SignedPackage.__required_keys__ for row in packages)
            or len({row['file'] for row in packages}) != len(packages) or {row["file"] for row in packages} != {
            name for name in names if name.endswith("." + receipt["family"])}):
        raise ValueError("repository final package inventory is incomplete")
    for row in packages:
        if (row['architecture'] not in architectures() or not isinstance(row['native_version'], str) or not row['native_version']
                or not isinstance(row['input_sha256'], str) or not re.fullmatch('[a-f0-9]{64}', row['input_sha256'])):
            raise ValueError('repository package has an invalid native identity')
        selected = next(item for item in objects if item["path"] == row["file"])
        if row["sha256"] != selected["sha256"]:
            raise ValueError("repository final package hash differs from its inventory")
    return objects


def admit(receipt: dict, directory: Path, catalog: Path, rehearsal=False):
    objects = validate_manifest(receipt, catalog, rehearsal)
    names = [row["path"] for row in objects]
    observed = {p.relative_to(directory).as_posix() for p in directory.rglob("*")
                if p.is_file() and p.name != "generation.json"}
    if observed != set(names):
        raise ValueError("selected repository inventory is incomplete or contains unexpected files")
    for row in objects:
        check_bytes(selected_object(directory, row["path"]), row["sha256"], row["size"])
    if receipt["family"] == "deb":
        apt(directory, receipt["channel"], catalog, rehearsal, receipt["packages"])
    else:
        for row in receipt["packages"]:
            verify("rpm", selected_object(directory, row["file"]), None, catalog, rehearsal)
        rpm(directory, catalog, rehearsal, receipt["packages"])
