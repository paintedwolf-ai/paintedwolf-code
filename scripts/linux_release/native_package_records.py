"""Native candidate inventories and signed repository receipts."""

from typing import TypedDict


class DiagnosticPackage(TypedDict):
    file: str
    source_path: str
    sha256: str
    bytes: int


class PartialDiagnostics(TypedDict):
    format_version: int
    scope: str
    source_commit: str
    source_tree: str
    controller_commit: str
    complete_candidate: bool
    installed_qualified: bool
    publication_authority: bool
    packages: list[DiagnosticPackage]


class CandidateSelection(TypedDict):
    format_version: int
    source: dict
    provenance: dict
    partial: bool
    qualification_authority: bool
    publication_authority: bool


class NixSourceSelection(CandidateSelection):
    nix_source_build: dict


class CandidatePackage(TypedDict):
    family: str
    file: str
    architecture: str
    sha256: str
    bytes: int


class CandidateInventory(TypedDict):
    format_version: int
    source_commit: str
    version: str
    platform: str
    architecture: str
    packages: list[CandidatePackage]
    qualification_status: str
    published: bool


class PackageInput(TypedDict):
    file: str
    sha256: str
    native_version: str


class PacmanSelection(TypedDict):
    format_version: int
    source_commit: str
    version: str
    architecture: str
    packages: list[PackageInput]


class PackageIdentity(PackageInput):
    architecture: str


class SignedPackage(PackageIdentity):
    """The published pool path and digest, with the original input digest."""
    input_sha256: str


class RepositoryObject(TypedDict):
    path: str
    sha256: str
    size: int


class PacmanManifest(TypedDict):
    format_version: int
    family: str
    source_commit: str
    signing_generation: int
    key_fingerprint: str
    inventory_sha256: str
    packages: list[PackageIdentity]
    version: str
    architecture: str
    channel: str
    repository: str
    rehearsal: bool
    objects: list[RepositoryObject]
    reader_consistency: str


def package_manifest(source_commit: str, version: str, packages: list[PackageIdentity]) -> dict:
    return {"format_version": 1, "source_commit": source_commit, "version": version, "packages": packages}


class SetupPackage(TypedDict):
    file: str
    sha256: str
    bytes: int


class SetupFile(TypedDict):
    path: str
    sha256: str


class SetupReceipt(TypedDict):
    format_version: int
    family: str
    source_commit: str
    version: str
    channel: str
    repository_generation: str
    inventory_sha256: str
    signing_generation: int
    key_fingerprint: str
    rehearsal: bool
    published: bool
    package: SetupPackage
    installed_files: list[SetupFile]


# Every case the native pacman rehearsal proves without object storage, in the order it reports them.
PACMAN_FIXTURE_CASES = (
    "native-makepkg", "signed-database-and-files", "embedded-package-signature",
    "wrong-key", "production-refuses-fixture", "changed-package", "missing-object",
    "channel-mismatch", "retained-generations", "native-repository-Syu-upgrade",
    "actual-pacman-file-ownership",
    "pacman-database-signature-mismatch-refused", "stale-publisher-refused",
    "retained-repository-recovery", "withdrawal-preserves-installed-package",
    "explicit-key-rotation", "installed-successor-key-refusal", "withdrawn-reoffer-refused",
)


class RepositoryRehearsal(TypedDict):
    format_version: int
    rehearsal: bool
    application_qualified: bool
    architecture: str
    published: bool
    isolated_r2_published: bool
    storage_prefix: str | None
    generations: list[dict]
    cases: list[str]
