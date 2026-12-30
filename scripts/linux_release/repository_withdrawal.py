"""Withdraw a halted release from every Linux repository channel with a retained replacement generation."""

from __future__ import annotations

import argparse
import hashlib
import json
import re
from pathlib import Path, PurePosixPath
import shutil
import subprocess
import sys
import tempfile

_SCRIPTS_DIR = str(Path(__file__).resolve().parents[1])
if _SCRIPTS_DIR not in sys.path:
    sys.path.insert(0, _SCRIPTS_DIR)

from ci_policy.download import download_file, fetch_bytes

from release_distribution import DamagedStorageRecord
from scripts.release_semver import release_channels, parse

from . import pacman_validation, repository_validation
from . import native_repositories
from .pacman_publication import publish as publish_pacman_tree
from .r2_objects import current, public_bytes, public_optional_bytes, put
from .release_repositories import STORAGE_PREFIX, withdrawal_key, publication_configuration, repository_publishers, retain_generation
from release_distribution_contract.platforms import LEGACY_PLATFORMS, ORIGIN, load_platforms, supported_platforms
from .support_matrix import package_families
from .repository_objects import (activation_plan, client_configuration_path, encoded,
                                 marker as activation_marker_record, validate_pending_marker)
from .repository_operations import transition as repository_transition, version_marker
from .repository_transaction import publish as publish_native_tree
from .signing import CATALOG

MAX_GENERATIONS = 4096
MAX_MANIFEST_BYTES = 256 << 20

# Retired architectures remain withdrawable after their catalog rows stop publishing.
RETAINED_MACHINES = sorted({row["artifact_arch"] for catalog in (load_platforms(LEGACY_PLATFORMS), supported_platforms())
                            for row in catalog.values() if row["goos"] == "linux"})
CHANNELS = [(family, channel, architecture) for channel in release_channels()
            for family, rule in package_families().items()
            for architecture in (RETAINED_MACHINES if rule["repository_setup"] == "pacman-config" else [None])]


def state_key(family: str, channel: str, architecture: str | None, *, storage_prefix=STORAGE_PREFIX) -> str:
    return "/".join([storage_prefix, "channels", family, channel, *([architecture] if architecture else []), "current.json"])


def pending_key(family: str, channel: str, architecture: str | None, *, storage_prefix=STORAGE_PREFIX) -> str:
    return "/".join([storage_prefix, "channels", family, channel, *([architecture] if architecture else []), "pending.json"])


class MissingRetainedGeneration(ValueError):
    def __init__(self, family, channel, architecture, selected, versions, *, code="NATIVE_REPLACEMENT_UNAVAILABLE"):
        self.reason = {"code": code, "family": family, "channel": channel, "architecture": architecture,
                       "selected_version": selected, "retained_versions": sorted(versions)}
        super().__init__(json.dumps(self.reason, sort_keys=True))


def retained_generations(read, directory, *, enumerate_prefixes=None, storage_prefix=STORAGE_PREFIX):
    from scripts.release_storage.listing import prefixes
    enumerate_prefixes = enumerate_prefixes or prefixes
    records, size = [], 0
    for number, prefix in enumerate(enumerate_prefixes(storage_prefix + "/generations/"), 1):
        selected = prefix.removeprefix(storage_prefix + "/generations/").removesuffix("/")
        if number > MAX_GENERATIONS or not re.fullmatch("[a-f0-9]{64}", selected):
            raise ValueError("retained generation enumeration exceeds its count or identity bound")
        receipt = read(prefix + "generation.json", directory)
        if receipt is None:
            continue
        if not isinstance(receipt, dict):
            raise ValueError("retained generation manifest is unavailable")
        raw = encoded(receipt)
        size += len(raw)
        if size > MAX_MANIFEST_BYTES or hashlib.sha256(raw).hexdigest() != selected:
            raise ValueError("retained generation inventory exceeds its byte bound or differs from its identity")
        if (type(receipt.get("format_version")) is not int or receipt.get("format_version") != 1 or receipt.get("family") not in package_families()
                or receipt.get("channel") not in release_channels() or type(receipt.get("rehearsal")) is not bool
                or not isinstance(receipt.get("version"), str) or not isinstance(receipt.get("packages"), list)):
            raise ValueError("retained generation has an unsupported publication shape")
        parse(receipt["version"])
        records.append(receipt)
    return records


def _pending_withdrawal(selected, family, channel, architecture, active,
                        read, directory, catalog, rehearsal, storage_prefix):
    if (active is None or active.get("operation") != "withdraw"
            or active.get("withdrawn_version") != selected["bad"]):
        return None
    pending = read(pending_key(family, channel, architecture, storage_prefix=storage_prefix), directory)
    if not isinstance(pending, dict) or pending.get("state") != "pending":
        return None
    plan = pending.get("plan")
    if not isinstance(plan, dict):
        raise ValueError("repository pending activation requires exact operation recovery")
    if plan.get("generation") != active.get("generation"):
        return None
    if (plan.get("operation") != "withdraw"
            or plan.get("expected") != active.get("previous")
            or plan.get("activation_sha256") != hashlib.sha256(encoded(active)).hexdigest()):
        raise ValueError("repository pending activation requires exact operation recovery")
    receipt = read(f"{storage_prefix}/generations/{active['generation']}/generation.json", directory)
    if not isinstance(receipt, dict) or hashlib.sha256(encoded(receipt)).hexdigest() != active["generation"]:
        raise ValueError("retained generation manifest is unavailable")
    good = selected["last_good"]
    expected_version = good if good is not None and not selected["last_good_legacy"] else selected["bad"]
    expected_empty = good is None or selected["last_good_legacy"]
    if receipt.get("version") != expected_version or (receipt.get("packages") == []) is not expected_empty:
        raise ValueError("repository pending activation requires exact operation recovery")
    validator = pacman_validation if family == "pacman" else repository_validation
    validator.validate_manifest(receipt, catalog, rehearsal)
    return {"action": "withdraw", "storage_prefix": storage_prefix, "rehearsal": rehearsal,
            "family": family, "channel": channel, "architecture": architecture, "bad": selected["bad"],
            "active": active["previous"], "replacement": active["generation"],
            "receipt": receipt, "resign": False}


class StaleWithdrawalPlan(ValueError):
    """Origin state changed after prepare; the operator must run prepare again."""


def _read_pending_record(read, record_key: str, directory: Path):
    try:
        return read(record_key, directory)
    except (json.JSONDecodeError, DamagedStorageRecord) as error:
        raise ValueError(
            f"damaged pending activation record {record_key}: {error}; "
            f"inspect {record_key} against current.json and repair it before retrying the halt"
        ) from error
    except ValueError as error:
        raise ValueError(
            f"could not read pending activation record {record_key}: {error}; retry the halt"
        ) from error


def _validate_pending_record(pending, storage_prefix, base_url, record_key: str):
    try:
        return validate_pending_marker(pending, storage_prefix, base_url)
    except ValueError as error:
        plan = pending.get("plan") if isinstance(pending, dict) else None
        if (isinstance(plan, dict)
                and (plan.get("storage_prefix") != storage_prefix or plan.get("base_url") != base_url)):
            raise ValueError(
                f"pending activation record {record_key} belongs to another origin ({error}); "
                f"verify the target storage prefix and base URL before retrying the halt"
            ) from error
        raise ValueError(
            f"damaged pending activation record {record_key}: {error}; "
            f"inspect {record_key} against current.json and repair it before retrying the halt"
        ) from error


def _active_pending_publish(pending, active, storage_prefix, base_url, record_key: str | None = None) -> bool:
    plan = (_validate_pending_record(pending, storage_prefix, base_url, record_key)
            if record_key is not None else validate_pending_marker(pending, storage_prefix, base_url))
    if pending["state"] != "pending" or active.get("operation") not in ("publish", "recover", "rotate"):
        return False
    # A retry can name the already active generation instead of its predecessor.
    expected = plan.get("expected")
    return (expected in (active.get("previous"), active["generation"])
            and plan == activation_plan(active, expected, storage_prefix, base_url, "activate", active, None))


def _expected_activation_record(pending_receipt, active, expected_prev, operation, family, pending_gen):
    record = repository_transition(pending_receipt, active, expected_prev, operation)
    if family != "pacman":
        record = {**record, "configuration": client_configuration_path(pending_gen)}
    return record


def _pending_publish_of_halted(selected, family, channel, architecture, active,
                               read, directory, catalog, rehearsal, storage_prefix, base_url):
    p_key = pending_key(family, channel, architecture, storage_prefix=storage_prefix)
    pending = _read_pending_record(read, p_key, directory)
    if pending is None:
        return None
    plan = _validate_pending_record(pending, storage_prefix, base_url, p_key)
    if pending["state"] != "pending":
        return None
    pending_gen = plan["generation"]
    pending_receipt = read(f"{storage_prefix}/generations/{pending_gen}/generation.json", directory)
    if not isinstance(pending_receipt, dict) or hashlib.sha256(encoded(pending_receipt)).hexdigest() != pending_gen:
        raise ValueError("retained generation manifest is unavailable")
    validator = pacman_validation if family == "pacman" else repository_validation
    validator.validate_manifest(pending_receipt, catalog, rehearsal)
    if (pending_receipt.get("family") != family
            or pending_receipt.get("channel") != channel
            or pending_receipt.get("architecture") != architecture
            or pending_receipt.get("rehearsal") is not rehearsal):
        raise ValueError("repository pending activation differs from the protected origin")
    if pending_receipt.get("version") != selected["bad"]:
        return None
    if not pending_receipt.get("packages"):
        if (plan["operation"] == "publish" and plan["expected"] is None
                and (active is None or active.get("generation") == pending_gen)):
            expected_record = _expected_activation_record(pending_receipt, active, None, "publish", family, pending_gen)
            activation_plan(expected_record, None, storage_prefix, base_url, "activate", active, pending)
            return {
                "kind": "resume_empty_publish",
                "operation": "publish",
                "expected": None,
                "generation": pending_gen,
                "receipt": pending_receipt,
                "pending_plan": plan,
            }
        return None
    expected_prev = active["generation"] if active is not None else None
    if plan["operation"] not in {"publish", "rotate", "recover"} or plan["expected"] != expected_prev:
        raise ValueError("repository pending activation requires exact operation recovery")
    expected_record = _expected_activation_record(pending_receipt, active, expected_prev, plan["operation"], family, pending_gen)
    activation_plan(expected_record, expected_prev, storage_prefix, base_url, "activate", active, pending)
    return {
        "kind": "pending_publish",
        "operation": plan["operation"],
        "expected": plan["expected"],
        "generation": pending_gen,
        "receipt": pending_receipt,
        "pending_plan": plan,
    }


def _pending_generation_is_public(family, channel, architecture, pending_receipt, pending_gen,
                                  active_gen, storage_prefix, base_url, read_public) -> bool:
    base = base_url.rstrip("/")
    channel_prefix = "/".join([storage_prefix, "channels", family, channel, *([architecture] if architecture else [])])
    gen_prefix = f"{storage_prefix}/generations/{pending_gen}"

    def read_channel(rel: str) -> bytes | None:
        return read_public(f"{base}/{channel_prefix}/{rel}")

    def read_gen(rel: str) -> bytes:
        data = read_public(f"{base}/{gen_prefix}/{rel}")
        if data is None:
            raise ValueError(f"retained generation object {rel!r} is unavailable")
        return data

    def read_active(rel: str) -> bytes | None:
        if active_gen is None:
            return None
        return read_public(f"{base}/{storage_prefix}/generations/{active_gen}/{rel}")

    if family == "deb":
        live_inrelease = read_channel(f"dists/{channel}/InRelease")
        if (live_inrelease is not None and live_inrelease == read_gen(f"dists/{channel}/InRelease")
                and (active_gen is None or live_inrelease != read_active(f"dists/{channel}/InRelease"))):
            return True
        if active_gen is None:
            live_release = read_channel(f"dists/{channel}/Release")
            live_release_gpg = read_channel(f"dists/{channel}/Release.gpg")
            if (live_release is not None and live_release_gpg is not None
                    and live_release == read_gen(f"dists/{channel}/Release")
                    and live_release_gpg == read_gen(f"dists/{channel}/Release.gpg")):
                return True
        return False
    if family == "rpm":
        live_mirrorlist = read_channel("mirrorlist")
        return live_mirrorlist is not None and f"/generations/{pending_gen}".encode() in live_mirrorlist
    repo = pending_receipt["repository"]
    live_db = read_channel(f"{repo}.db")
    return live_db is not None and live_db == read_gen(f"{repo}.db")


def _pending_refusal_message(plan, read, directory, storage_prefix) -> str:
    if isinstance(plan, dict) and isinstance(plan.get("generation"), str) and re.fullmatch("[0-9a-f]{64}", plan["generation"]):
        foreign = read(f"{storage_prefix}/generations/{plan['generation']}/generation.json", directory)
        if isinstance(foreign, dict) and isinstance(foreign.get("version"), str):
            return f"repository pending activation for {foreign['version']} requires exact operation recovery"
    return "repository pending activation requires exact operation recovery"


def _resume_pending_target(family, channel, architecture, active, target_receipt,
                           read, directory, catalog, rehearsal, storage_prefix, base_url):
    p_key = pending_key(family, channel, architecture, storage_prefix=storage_prefix)
    pending = _read_pending_record(read, p_key, directory)
    if pending is None:
        return None
    plan = _validate_pending_record(pending, storage_prefix, base_url, p_key)
    if pending["state"] != "pending":
        return None
    if _active_pending_publish(pending, active, storage_prefix, base_url, p_key):
        return "complete_pending_publish"
    if plan["operation"] != "withdraw" or plan["expected"] != active["generation"]:
        raise ValueError(_pending_refusal_message(plan, read, directory, storage_prefix))
    pending_gen = plan["generation"]
    pending_receipt = read(f"{storage_prefix}/generations/{pending_gen}/generation.json", directory)
    if not isinstance(pending_receipt, dict) or hashlib.sha256(encoded(pending_receipt)).hexdigest() != pending_gen:
        raise ValueError("retained generation manifest is unavailable")
    validator = pacman_validation if family == "pacman" else repository_validation
    validator.validate_manifest(pending_receipt, catalog, rehearsal)
    matches = (restores_same(target_receipt, pending_receipt)
               if family == "deb" and bool(target_receipt["packages"])
               else pending_receipt == target_receipt)
    if not matches:
        raise ValueError("repository pending activation requires exact operation recovery")
    return pending_receipt, pending_gen


def prepare(distribution: dict, *, read=current, enumerate_prefixes=None, rehearsal=False, catalog=None,
            storage_prefix=STORAGE_PREFIX, base_url=ORIGIN, transport=None, read_public=None) -> list[dict]:
    """Resolve only the common plan's per-channel replacements from authenticated retained manifests."""
    from release_distribution_contract.halt_plan import validate
    validate(distribution)
    catalog = catalog or CATALOG
    publication_configuration(catalog, storage_prefix, base_url, rehearsal)
    if rehearsal and transport is None:
        raise ValueError("rehearsal withdrawal requires its explicit isolated transport")
    if transport is not None:
        read, enumerate_prefixes = transport.current, transport.prefixes
        if read_public is None:
            read_public = getattr(transport, "public_optional_bytes", None)
    if read_public is None:
        read_public = public_optional_bytes
    rows, targets, kept = [], [], []
    with tempfile.TemporaryDirectory(prefix="paintedwolf-linux-withdrawal-") as temporary:
        directory = Path(temporary)
        for selected in distribution["channels"]:
            for family, channel, architecture in CHANNELS:
                if channel != selected["channel"]:
                    continue
                active = read(state_key(family, channel, architecture, storage_prefix=storage_prefix), directory)
                if active is not None and active["version"] == selected["bad"] and active.get("packages") != []:
                    targets.append((selected, family, channel, architecture, active, None))
                else:
                    resumed = _pending_withdrawal(selected, family, channel, architecture, active,
                                                  read, directory, catalog, rehearsal, storage_prefix)
                    if resumed is not None:
                        rows.append(resumed)
                        continue
                    pending_hit = _pending_publish_of_halted(
                        selected, family, channel, architecture, active,
                        read, directory, catalog, rehearsal, storage_prefix, base_url,
                    )
                    if pending_hit is not None:
                        if pending_hit["kind"] == "resume_empty_publish":
                            rows.append({
                                "action": "withdraw", "storage_prefix": storage_prefix, "rehearsal": rehearsal,
                                "family": family, "channel": channel, "architecture": architecture,
                                "bad": selected["bad"], "active": None, "replacement": pending_hit["generation"],
                                "receipt": pending_hit["receipt"], "resign": False, "publish_empty": True,
                            })
                            continue
                        is_public = _pending_generation_is_public(
                            family, channel, architecture, pending_hit["receipt"], pending_hit["generation"],
                            active["generation"] if active is not None else None,
                            storage_prefix, base_url, read_public,
                        )
                        if is_public:
                            finish_pending = {k: pending_hit[k] for k in ("operation", "expected", "generation", "receipt")}
                            pending_active = {
                                "generation": finish_pending["generation"],
                                "version": finish_pending["receipt"]["version"],
                                "source_commit": finish_pending["receipt"].get("source_commit"),
                                "packages": finish_pending["receipt"]["packages"],
                            }
                            targets.append((selected, family, channel, architecture, pending_active, finish_pending))
                            continue
                        validator = pacman_validation if family == "pacman" else repository_validation
                        if active is not None:
                            active_receipt = read(f"{storage_prefix}/generations/{active['generation']}/generation.json", directory)
                            if (not isinstance(active_receipt, dict)
                                    or hashlib.sha256(encoded(active_receipt)).hexdigest() != active["generation"]):
                                raise ValueError("retained generation manifest is unavailable")
                            validator.validate_manifest(active_receipt, catalog, rehearsal)
                            rows.append({
                                "action": "withdraw", "storage_prefix": storage_prefix, "rehearsal": rehearsal,
                                "family": family, "channel": channel, "architecture": architecture,
                                "bad": selected["bad"], "active": active["generation"],
                                "replacement": active["generation"], "receipt": active_receipt, "resign": False,
                                "abort_pending": {
                                    "generation": pending_hit["generation"],
                                    "receipt": pending_hit["receipt"],
                                    "active_state": active,
                                    "pending_plan": pending_hit["pending_plan"],
                                },
                            })
                        else:
                            shape = {"family": family, "channel": channel, "version": selected["bad"],
                                     **({"architecture": architecture} if architecture else {})}
                            empty_receipt = read(withdrawal_key(shape, storage_prefix=storage_prefix), directory)
                            if (empty_receipt is None or empty_receipt.get("packages") != []
                                    or any(empty_receipt.get(key) != value for key, value in shape.items())
                                    or empty_receipt.get("source_commit") != pending_hit["receipt"].get("source_commit")):
                                raise ValueError(f"Linux {family} {channel} has no retained withdrawal generation for {selected['bad']}")
                            validator.validate_manifest(empty_receipt, catalog, rehearsal)
                            rows.append({
                                "action": "withdraw", "storage_prefix": storage_prefix, "rehearsal": rehearsal,
                                "family": family, "channel": channel, "architecture": architecture,
                                "bad": selected["bad"], "active": None,
                                "replacement": hashlib.sha256(encoded(empty_receipt)).hexdigest(),
                                "receipt": empty_receipt, "resign": False,
                                "abort_pending": {
                                    "generation": pending_hit["generation"],
                                    "receipt": pending_hit["receipt"],
                                    "active_state": None,
                                    "pending_plan": pending_hit["pending_plan"],
                                },
                            })
                        continue
                    kept.append({"action": "keep", "storage_prefix": storage_prefix, "rehearsal": rehearsal,
                                 "family": family, "channel": channel, "architecture": architecture, "bad": selected["bad"],
                                 "active": active["generation"] if active else None,
                                 "advertised_version": active["version"] if active else None})
        retained = retained_generations(read, directory, enumerate_prefixes=enumerate_prefixes, storage_prefix=storage_prefix) if any(
            selected["last_good"] is not None and not selected["last_good_legacy"] for selected, *_ in targets) else []
        for selected, family, channel, architecture, active, finish_pending in targets:
            bad, good = selected["bad"], selected["last_good"]
            if good is not None and not selected["last_good_legacy"]:
                available = [receipt for receipt in retained if receipt["family"] == family
                             and receipt["channel"] == channel and receipt.get("architecture") == architecture
                             and receipt["rehearsal"] is rehearsal and receipt["packages"]]
                matches = [receipt for receipt in available if receipt["version"] == good]
                if family == "deb" and len(matches) > 1 and all(restores_same(matches[0], other) for other in matches[1:]):
                    # Earlier halts re-signed this apt generation; every copy holds the same indexes and packages.
                    matches = [min(matches, key=lambda receipt: hashlib.sha256(encoded(receipt)).hexdigest())]
                if len(matches) != 1:
                    raise MissingRetainedGeneration(family, channel, architecture, good,
                        {receipt["version"] for receipt in available},
                        code="NATIVE_REPLACEMENT_UNAVAILABLE" if not matches else "NATIVE_REPLACEMENT_AMBIGUOUS")
                receipt = matches[0]
            else:
                shape = {"family": family, "channel": channel, "version": bad,
                         **({"architecture": architecture} if architecture else {})}
                receipt = read(withdrawal_key(shape, storage_prefix=storage_prefix), directory)
                if (receipt is None or receipt.get("packages") != []
                        or any(receipt.get(key) != value for key, value in shape.items())
                        or receipt.get("source_commit") != active.get("source_commit")):
                    raise ValueError(f"Linux {family} {channel} has no retained withdrawal generation for {bad}")
            validator = pacman_validation if family == "pacman" else repository_validation
            validator.validate_manifest(receipt, catalog, rehearsal)
            if finish_pending is not None:
                resumed_target = None
                complete_pending_publish = False
            else:
                resumed_target = _resume_pending_target(
                    family, channel, architecture, active, receipt,
                    read, directory, catalog, rehearsal, storage_prefix, base_url,
                )
                complete_pending_publish = resumed_target == "complete_pending_publish"
            if isinstance(resumed_target, tuple):
                receipt, replacement = resumed_target
                needs_resign = False
            else:
                replacement = hashlib.sha256(encoded(receipt)).hexdigest()
                # apt keeps an index cached from a later Release, so restoring an earlier apt offer needs a fresh one.
                needs_resign = family == "deb" and bool(receipt["packages"])
            rows.append({"action": "withdraw", "storage_prefix": storage_prefix, "rehearsal": rehearsal, "family": family, "channel": channel, "architecture": architecture, "bad": bad,
                         "active": active["generation"], "replacement": replacement,
                         "receipt": receipt, "resign": needs_resign,
                         **({"complete_pending_publish": True} if complete_pending_publish else {}),
                         **({"finish_pending": finish_pending} if finish_pending is not None else {})})
    return rows + kept


def restores_same(retained: dict, other: dict) -> bool:
    try:
        native_repositories.same_restore(retained, other)
    except (KeyError, TypeError, ValueError):
        return False
    return True


def retained_path(directory: Path, item: dict) -> Path:
    """A retained object lands inside the reconstruction directory, beside the generation record."""
    path = PurePosixPath(item["path"])
    if (not path.parts or path.is_absolute() or ".." in path.parts or path.as_posix() != item["path"]
            or path.parts == ("generation.json",)):
        raise ValueError(f"retained Linux generation lists an unsupported object path {item['path']!r}")
    return directory / path


def download(base_url: str, row: dict, directory: Path):
    """Reconstruct the retained generation from its public immutable objects."""
    targets = [(item, retained_path(directory, item)) for item in row["receipt"]["objects"]]
    for item, target in targets:
        target.parent.mkdir(parents=True, exist_ok=True)
        url = f"{base_url}/{row.get('storage_prefix', STORAGE_PREFIX)}/generations/{row['replacement']}/{item['path']}"
        try:
            download_file(
                url,
                target,
                max_bytes=item["size"],
                sha256=item["sha256"],
                headers={"User-Agent": "painted-wolf-release/1"},
                socket_timeout=60.0,
                total_timeout=300.0,
            )
        except ValueError as error:
            raise ValueError("retained Linux generation object differs from its inventory") from error
        if target.stat().st_size != item["size"]:
            raise ValueError("retained Linux generation object differs from its inventory")
    (directory / "generation.json").write_bytes(encoded(row["receipt"]))


def public_object(base_url: str, row: dict, generation: str, path: str, limit=1 << 20) -> bytes:
    url = f"{base_url}/{row.get('storage_prefix', STORAGE_PREFIX)}/generations/{generation}/{path}"
    try:
        return fetch_bytes(
            url,
            max_bytes=limit,
            headers={"User-Agent": "painted-wolf-release/1"},
            socket_timeout=60.0,
            total_timeout=180.0,
        )
    except ValueError as error:
        raise ValueError("retained Linux generation object exceeds its bound") from error


def resign(rows: list[dict], base_url: str, output: Path, private: Path, *, fetch=download, read=public_object,
           rehearsal=False, catalog=None, storage_prefix=STORAGE_PREFIX) -> list[dict]:
    """Sign a fresh Release, dated after the halted one, for every prepared apt restore."""
    catalog = catalog or CATALOG
    publication_configuration(catalog, storage_prefix, base_url, rehearsal)
    result = []
    for row in rows:
        if not row.get("resign"):
            result.append(row)
            continue
        if row["action"] != "withdraw" or row["family"] != "deb" or row.get("storage_prefix") != storage_prefix:
            raise ValueError("only a prepared apt restore can be re-signed")
        retained = row["receipt"]
        if hashlib.sha256(encoded(retained)).hexdigest() != row["replacement"]:
            raise ValueError("prepared apt restore differs from its retained generation")
        halted = native_repositories.release_date(read(base_url, row, row["active"], f"dists/{row['channel']}/Release"))
        directory = Path(tempfile.mkdtemp(prefix=".resign-", dir=output))
        try:
            fetch(base_url, row, directory)
            receipt = native_repositories.resign(retained, directory, catalog, private, rehearsal, after=halted)
            repository_validation.admit(receipt, directory, catalog, rehearsal)
            identity = hashlib.sha256(encoded(receipt)).hexdigest()
            (directory / "generation.json").write_bytes(encoded(receipt))
            (output / "generations").mkdir(exist_ok=True)
            directory.rename(output / "generations" / identity)
        finally:
            shutil.rmtree(directory, ignore_errors=True)
        result.append({**row, "receipt": receipt, "replacement": identity, "restores": row["replacement"], "retained": retained})
    return result


def signed_copy(signed: Path):
    def fetch(base_url, row, directory):
        source = signed / "generations" / row["replacement"]
        for item in row["receipt"]["objects"]:
            target = retained_path(directory, item)
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(retained_path(source, item), target)
        (directory / "generation.json").write_bytes(encoded(row["receipt"]))
    return fetch


def _verify_abort_origin_state(row: dict, abort: dict, read, storage_prefix: str, base_url: str) -> None:
    with tempfile.TemporaryDirectory(prefix="paintedwolf-linux-abort-check-") as check_tmp:
        check_dir = Path(check_tmp)
        s_key = state_key(row["family"], row["channel"], row["architecture"], storage_prefix=storage_prefix)
        p_key = pending_key(row["family"], row["channel"], row["architecture"], storage_prefix=storage_prefix)
        current_active = read(s_key, check_dir)
        expected_active = abort.get("active_state")
        if current_active != expected_active:
            raise StaleWithdrawalPlan(
                f"repository active state {s_key} differs from the prepared abort plan; prepare again"
            )
        current_pending = _read_pending_record(read, p_key, check_dir)
        if current_pending is None:
            raise StaleWithdrawalPlan(
                f"repository pending activation {p_key} disappeared before abort; prepare again"
            )
        current_plan = _validate_pending_record(current_pending, storage_prefix, base_url, p_key)
        expected_plan = abort.get("pending_plan")
        already_aborted = (
            current_pending["state"] == "completed"
            and expected_active is not None
            and current_plan["generation"] == expected_active["generation"]
        )
        if not already_aborted and (current_pending["state"] != "pending" or current_plan != expected_plan):
            raise StaleWithdrawalPlan(
                f"repository pending activation {p_key} differs from the prepared abort plan; prepare again"
            )


def apply(rows: list[dict], base_url: str, *, fetch=download, signed: Path | None = None, publishers=None, rehearsal=False,
          catalog=None, storage_prefix=STORAGE_PREFIX, transport=None, read=current) -> list[dict]:
    catalog = catalog or CATALOG
    publication_configuration(catalog, storage_prefix, base_url, rehearsal)
    if rehearsal and transport is None:
        raise ValueError("rehearsal withdrawal requires its explicit isolated transport")
    if any(row.get("storage_prefix") != storage_prefix or row.get("rehearsal") is not rehearsal
           or row.get("action") not in {"withdraw", "keep"} for row in rows):
        raise ValueError("withdrawal target differs from the prepared trust mode or namespace")
    for row in rows:
        if row.get("resign") and (signed is None or "restores" not in row
                                  or hashlib.sha256(encoded(row["retained"])).hexdigest() != row["restores"]
                                  or hashlib.sha256(encoded(row["receipt"])).hexdigest() != row["replacement"]):
            raise ValueError("an apt restore requires its re-signed generation")
        if row.get("resign"):
            native_repositories.same_restore(row["retained"], row["receipt"])
        if row.get("finish_pending") is not None:
            finish = row["finish_pending"]
            if (not isinstance(finish, dict)
                    or finish.get("operation") not in {"publish", "rotate", "recover"}
                    or finish.get("generation") != row["active"]
                    or not isinstance(finish.get("receipt"), dict)
                    or hashlib.sha256(encoded(finish["receipt"])).hexdigest() != finish["generation"]):
                raise ValueError("pending publication recovery differs from the prepared plan")
        if row.get("abort_pending") is not None:
            abort = row["abort_pending"]
            if (not isinstance(abort, dict)
                    or not isinstance(abort.get("generation"), str)
                    or not re.fullmatch("[0-9a-f]{64}", abort["generation"])
                    or not isinstance(abort.get("receipt"), dict)
                    or hashlib.sha256(encoded(abort["receipt"])).hexdigest() != abort["generation"]):
                raise ValueError("pending publication abort differs from the prepared plan")
    upload, verify = (transport.put, transport.public_bytes) if transport is not None else (put, public_bytes)
    read = transport.current if transport is not None else read
    if publishers is None:
        publishers = repository_publishers()
    results, stale_errors, retry_errors = [], [], []
    for row in rows:
        if row["action"] == "keep":
            continue
        def authorize(request, row=row):
            if (request["operation"] != "withdraw" or request["expected"] != row["active"]
                    or request["manifest"] != row["receipt"] or request["catalog"] != catalog
                    or request["storage_prefix"] != storage_prefix):
                raise ValueError("Linux withdrawal differs from its prepared plan")
            return True
        try:
            if row.get("abort_pending") is not None:
                _verify_abort_origin_state(row, row["abort_pending"], read, storage_prefix, base_url)
            with tempfile.TemporaryDirectory(prefix="paintedwolf-linux-retained-") as temporary:
                directory = Path(temporary)
                if row.get("resign"):
                    # The restore still names the exact generation the halt plan selected.
                    with tempfile.TemporaryDirectory() as scratch:
                        retained = read(f"{storage_prefix}/generations/{row['restores']}/generation.json", Path(scratch))
                    if retained != row["retained"]:
                        raise ValueError("re-signed apt restore lost its retained generation")
                    signed_copy(signed)(base_url, row, directory)
                    retain_generation(row["receipt"], directory, base_url, catalog, storage_prefix, rehearsal, upload, verify)
                else:
                    fetch(base_url, row, directory)
                if row.get("abort_pending") is not None:
                    abort = row["abort_pending"]
                    _verify_abort_origin_state(row, abort, read, storage_prefix, base_url)
                    base = base_url.rstrip("/")
                    marker_doc = {
                        "format_version": 1,
                        "operation": "withdraw",
                        "generation": abort["generation"],
                        "replacement_generation": row["replacement"],
                        "version": abort["receipt"]["version"],
                        "family": row["family"],
                        "channel": row["channel"],
                        **({"architecture": row["architecture"]} if row["architecture"] else {}),
                    }
                    with tempfile.TemporaryDirectory(prefix="paintedwolf-linux-abort-") as abort_tmp:
                        abort_dir = Path(abort_tmp)
                        tombstone = abort_dir / "withdrawal.json"
                        tombstone.write_bytes(encoded(marker_doc))
                        gen_marker_key = f"{storage_prefix}/withdrawn/{abort['generation']}.json"
                        upload(gen_marker_key, tombstone)
                        verify(f"{base}/{gen_marker_key}", tombstone)
                        ver_marker_key = f"{storage_prefix}/{version_marker(marker_doc).as_posix()}"
                        upload(ver_marker_key, tombstone)
                        verify(f"{base}/{ver_marker_key}", tombstone)
                        if abort.get("active_state") is None:
                            def authorize_empty_publish(request, row=row):
                                if (request["operation"] != "publish" or request["expected"] is not None
                                        or request["manifest"] != row["receipt"] or request["catalog"] != catalog
                                        or request["storage_prefix"] != storage_prefix):
                                    raise ValueError("Linux empty withdrawal publication differs from its prepared plan")
                                return True
                            results.append(publishers[row["family"]](
                                row["receipt"], directory, catalog, storage_prefix, base_url,
                                None, rehearsal, "publish", "activate", authorize=authorize_empty_publish,
                                **({"transport": transport} if transport is not None else {}),
                            ))
                        else:
                            active_state = abort["active_state"]
                            origin = f"{base}/{storage_prefix}"
                            if row["family"] == "pacman":
                                publish_pacman_tree(row["receipt"], directory, abort_dir / "origin", origin, catalog, None, rehearsal)
                                ch_path = f"channels/pacman/{row['channel']}/{row['architecture']}"
                                selected_dir = abort_dir / "origin" / ch_path
                                for suffix in ["files", "db"]:
                                    for ending in [f".{suffix}.tar.gz.sig", f".{suffix}.sig", f".{suffix}.tar.gz", f".{suffix}"]:
                                        name = row["receipt"]["repository"] + ending
                                        remote = f"{storage_prefix}/{ch_path}/{name}"
                                        upload(remote, selected_dir / name, True)
                                        verify(f"{base}/{remote}", selected_dir / name, True)
                            else:
                                publish_native_tree(row["receipt"], directory, abort_dir / "origin", origin, catalog, None, rehearsal)
                                ch_path = f"channels/{row['family']}/{row['channel']}"
                                ch_dir = abort_dir / "origin" / ch_path
                                authority = {"inrelease": f"dists/{row['channel']}/InRelease", "mirrorlist": "mirrorlist"}[
                                    package_families()[row["family"]]["repository_activation"]]
                                for source in sorted(ch_dir.rglob("*")):
                                    if not source.is_file():
                                        continue
                                    rel = source.relative_to(ch_dir).as_posix()
                                    if rel in {authority, "current.json"} or "/by-hash/" in rel or rel.startswith("pool/"):
                                        continue
                                    remote = f"{storage_prefix}/{ch_path}/{rel}"
                                    upload(remote, source, True)
                                    verify(f"{base}/{remote}", source, True)
                                auth_remote = f"{storage_prefix}/{ch_path}/{authority}"
                                upload(auth_remote, ch_dir / authority, True)
                                verify(f"{base}/{auth_remote}", ch_dir / authority, True)
                            p_key = pending_key(row["family"], row["channel"], row["architecture"], storage_prefix=storage_prefix)
                            completed_plan = {
                                "format_version": 1,
                                "generation": active_state["generation"],
                                "activation_sha256": hashlib.sha256(encoded(active_state)).hexdigest(),
                                "expected": active_state.get("previous"),
                                "operation": active_state["operation"],
                                "storage_prefix": storage_prefix,
                                "base_url": base_url,
                                "phase": "activate",
                            }
                            completed = abort_dir / "pending-completed.json"
                            completed.write_bytes(encoded(activation_marker_record(completed_plan, "completed")))
                            upload(p_key, completed, True)
                            verify(f"{base}/{p_key}", completed, True)
                            results.append({**active_state, "storage_prefix": storage_prefix, "public_verified": True, "publication_phase": "activated"})
                    continue
                if row.get("publish_empty"):
                    def authorize_empty_publish(request, row=row):
                        if (request["operation"] != "publish" or request["expected"] is not None
                                or request["manifest"] != row["receipt"] or request["catalog"] != catalog
                                or request["storage_prefix"] != storage_prefix):
                            raise ValueError("Linux empty withdrawal publication differs from its prepared plan")
                        return True
                    results.append(publishers[row["family"]](
                        row["receipt"], directory, catalog, storage_prefix, base_url,
                        None, rehearsal, "publish", "activate", authorize=authorize_empty_publish,
                        **({"transport": transport} if transport is not None else {}),
                    ))
                    continue
                if row.get("finish_pending") is not None:
                    finish = row["finish_pending"]
                    with tempfile.TemporaryDirectory(prefix="paintedwolf-linux-pending-") as pending_tmp:
                        scratch = Path(pending_tmp)
                        p_key = pending_key(row["family"], row["channel"], row["architecture"], storage_prefix=storage_prefix)
                        active_state = read(state_key(row["family"], row["channel"], row["architecture"], storage_prefix=storage_prefix), scratch)
                        pending_state = _read_pending_record(read, p_key, scratch)
                        if active_state is None or active_state.get("generation") != finish["generation"]:
                            def authorize_pending(request, finish=finish):
                                if (request["operation"] != finish["operation"]
                                        or request["expected"] != finish["expected"]
                                        or request["manifest"] != finish["receipt"]
                                        or request["catalog"] != catalog
                                        or request["storage_prefix"] != storage_prefix):
                                    raise ValueError("Linux pending publication differs from its prepared plan")
                                return True
                            # State reads may leave files. Only manifest objects belong in the admitted tree.
                            pending_dir = scratch / "generation"
                            pending_dir.mkdir()
                            fetch(base_url, {"replacement": finish["generation"], "receipt": finish["receipt"],
                                             "storage_prefix": storage_prefix}, pending_dir)
                            publishers[row["family"]](
                                finish["receipt"], pending_dir, catalog, storage_prefix, base_url,
                                finish["expected"], rehearsal, finish["operation"], "activate",
                                authorize=authorize_pending,
                                **({"transport": transport} if transport is not None else {}),
                            )
                        elif pending_state is not None:
                            _validate_pending_record(pending_state, storage_prefix, base_url, p_key)
                            if _active_pending_publish(pending_state, active_state, storage_prefix, base_url, p_key):
                                completed = scratch / "pending-completed.json"
                                completed.write_bytes(encoded(activation_marker_record(pending_state["plan"], "completed")))
                                upload(p_key, completed, True)
                                verify(f"{base_url.rstrip('/')}/{p_key}", completed, True)
                if row.get("complete_pending_publish"):
                    with tempfile.TemporaryDirectory() as scratch:
                        scratch_dir = Path(scratch)
                        p_key = pending_key(row["family"], row["channel"], row["architecture"], storage_prefix=storage_prefix)
                        active_state = read(state_key(row["family"], row["channel"], row["architecture"], storage_prefix=storage_prefix), scratch_dir)
                        pending_state = _read_pending_record(read, p_key, scratch_dir)
                        if pending_state is not None:
                            _validate_pending_record(pending_state, storage_prefix, base_url, p_key)
                            if (isinstance(active_state, dict) and active_state.get("generation") == row["active"]
                                    and _active_pending_publish(pending_state, active_state, storage_prefix, base_url, p_key)):
                                completed = scratch_dir / "pending-completed.json"
                                completed.write_bytes(encoded(activation_marker_record(pending_state["plan"], "completed")))
                                upload(p_key, completed, True)
                                verify(f"{base_url.rstrip('/')}/{p_key}", completed, True)
                results.append(publishers[row["family"]](row["receipt"], directory, catalog, storage_prefix, base_url,
                                                         row["active"], rehearsal, "withdraw", "activate", authorize=authorize,
                                                         **({"transport": transport} if transport is not None else {})))
        except StaleWithdrawalPlan as error:
            stale_errors.append(f"{row['family']} {row['channel']} (prepare again): {error}")
        except (OSError, ValueError, KeyError, subprocess.SubprocessError) as error:
            retry_errors.append(f"{row['family']} {row['channel']} (retry): {error}")
    if stale_errors and retry_errors:
        raise ValueError(
            "Linux withdrawal requires separate next steps — "
            "prepare again: " + "; ".join(stale_errors) + "; "
            "retry: " + "; ".join(retry_errors)
        )
    if stale_errors:
        raise ValueError("Linux withdrawal plan is stale; prepare again: " + "; ".join(stale_errors))
    if retry_errors:
        raise ValueError("Linux withdrawal needs a retry: " + "; ".join(retry_errors))
    return results


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("operation", choices=["prepare", "resign", "apply"])
    parser.add_argument("--file", type=Path, required=True)
    parser.add_argument("--distribution-plan", type=Path)
    parser.add_argument("--signed", type=Path, help="re-signed apt restores: resign writes them, apply reads them")
    parser.add_argument("--base-url", required=True)
    args = parser.parse_args()
    try:
        if args.operation == "prepare":
            if args.distribution_plan is None:
                parser.error("prepare requires --distribution-plan")
            args.file.write_text(json.dumps(prepare(json.loads(args.distribution_plan.read_bytes()), base_url=args.base_url.rstrip("/")), indent=2) + "\n")
        elif args.operation == "resign":
            if args.signed is None:
                parser.error("resign requires --signed")
            from .release_signing import private_key
            args.signed.mkdir(parents=True, exist_ok=False)
            with private_key() as private:
                rows = resign(json.loads(args.file.read_text()), args.base_url.rstrip("/"), args.signed, private)
            (args.signed / "linux-withdrawal.json").write_text(json.dumps(rows, indent=2) + "\n")
        else:
            print(json.dumps(apply(json.loads(args.file.read_text()), args.base_url.rstrip("/"), signed=args.signed), indent=2))
    except (OSError, ValueError, KeyError, subprocess.SubprocessError) as exc:
        parser.exit(1, f"Linux repository withdrawal failed: {exc}\n")


if __name__ == "__main__":
    main()
