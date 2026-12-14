"""Package identities before and after repository signing."""

from typing import TypedDict


class PackageIdentity(TypedDict):
    file: str
    sha256: str
    architecture: str
    native_version: str


class SignedPackage(PackageIdentity):
    """The published pool path and digest, with the original input digest."""
    input_sha256: str


def package_manifest(source_commit: str, version: str, packages: list[PackageIdentity]) -> dict:
    return {"format_version": 1, "source_commit": source_commit, "version": version, "packages": packages}
