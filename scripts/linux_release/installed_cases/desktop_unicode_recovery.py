"""Installed Linux desktop drivers for external-files/unicode-and-uri-paths and recovery/credential-preservation."""
from __future__ import annotations

import hashlib
import os
from pathlib import Path
import stat
import tempfile
import time
import uuid

from .app import InstalledApp
from .desktop_ui import DesktopUI, interactive_window
from .process import run as run_installed_binary
from .profile_observer import project_for_owned_root
from .records import CaseFailed, CaseUnavailable, retain

CASES = frozenset({
    ("external-files", "unicode-and-uri-paths"),
    ("recovery", "credential-preservation"),
})

# Exercise non-ASCII Unicode, whitespace, and literal percent-encoded-looking segments without double-decoding.
UNICODE_FIXTURE_DIRNAME = "proj_café 日本語 100%20final"
CREDENTIAL_PROVIDER_ID = "openai"


def _confirm_open_project_if_prompted(app: InstalledApp) -> bool:
    """Click an 'Open project' confirmation button via AT-SPI if the desktop presents one."""
    with DesktopUI(app) as ui:
        for _identity, window in ui.windows():
            for node in ui.descendants(window):
                if not ui.visible(node):
                    continue
                if node.getRole() != ui.api.ROLE_PUSH_BUTTON:
                    continue
                name = (getattr(node, "name", "") or "").strip().lower()
                if name == "open project":
                    try:
                        node.queryAction().doAction(0)
                        return True
                    except Exception:
                        return False
    return False


def _poll_project_for_root(app: InstalledApp, project_dir: Path, *, timeout: float = 15.0) -> dict | None:
    deadline = time.monotonic() + timeout
    while True:
        record = project_for_owned_root(app, project_dir)
        if record is not None:
            return record
        if time.monotonic() >= deadline:
            return None
        time.sleep(0.25)


def _assert_capture_complete(app: InstalledApp, reason: str) -> None:
    if app.observations.get("capture_complete") is not True or app.observations.get("output_limit"):
        failure = CaseFailed(reason)
        failure.observations = {"desktop": app.observations}
        raise failure


def _run_unicode_and_uri_paths(binding: dict) -> tuple[dict, dict[str, bytes]]:
    with tempfile.TemporaryDirectory(prefix="pw-unicode-uri-") as tmpdir:
        project_dir = (Path(tmpdir) / UNICODE_FIXTURE_DIRNAME).resolve()
        project_dir.mkdir(parents=True, exist_ok=True)
        marker = project_dir / "README_café.txt"
        marker.write_text("unicode-uri-fixture\n", encoding="utf-8")

        # Launch 1: open the Unicode + %20 project via the installed `pw open` command.
        app1 = InstalledApp(binding)
        try:
            with app1:
                witness1 = interactive_window(app1)
                health1 = app1.request("GET", "/health")
                if health1.get("status") != 200:
                    raise CaseFailed("unicode-path-launch1-engine-unhealthy")
                open_result = run_installed_binary(binding, "pw", ["open", str(project_dir)], timeout=30)
                if open_result.get("exit_code") != 0:
                    failure = CaseFailed("installed-pw-open-unicode-path-failed")
                    failure.observations = {"pw_open": open_result, "project_dir": str(project_dir)}
                    raise failure
                confirmed = _confirm_open_project_if_prompted(app1)
                project_1 = _poll_project_for_root(app1, project_dir)
                if not isinstance(project_1, dict) or not project_1.get("project_id") or not project_1.get("root_id"):
                    failure = CaseFailed("unicode-path-not-persisted-in-store")
                    failure.observations = {"project_dir": str(project_dir), "confirmed_prompt": confirmed}
                    raise failure
        finally:
            app1.stop()
        _assert_capture_complete(app1, "unicode-path-launch1-capture-incomplete")

        # Launch 2: restart in the same profile and verify the exact canonical Unicode path survives.
        app2 = InstalledApp(binding)
        try:
            with app2:
                witness2 = interactive_window(app2)
                health2 = app2.request("GET", "/health")
                if health2.get("status") != 200:
                    raise CaseFailed("unicode-path-launch2-engine-unhealthy")
                project_2 = _poll_project_for_root(app2, project_dir)
                if project_2 != project_1:
                    failure = CaseFailed("unicode-path-did-not-survive-restart")
                    failure.observations = {
                        "project_dir": str(project_dir),
                        "project_before_restart": project_1,
                        "project_after_restart": project_2,
                    }
                    raise failure
                streams = app2.streams()
        finally:
            app2.stop()
        _assert_capture_complete(app2, "unicode-path-launch2-capture-incomplete")

    observations = {
        "project_dir": str(project_dir),
        "dirname": UNICODE_FIXTURE_DIRNAME,
        "confirmed_prompt": confirmed,
        "project_before_restart": project_1,
        "project_after_restart": project_2,
        "project_id_before_restart": project_1["project_id"],
        "project_id_after_restart": project_2["project_id"],
        "launch1_window": witness1,
        "launch2_window": witness2,
        "desktop": app2.observations,
    }
    return observations, streams


def _profile_dir() -> Path:
    return Path.home() / ".config" / "paintedwolf"


def _provider_is_configured(providers_payload: object, provider_id: str) -> bool:
    rows = providers_payload
    if isinstance(providers_payload, dict):
        rows = providers_payload.get("providers") or providers_payload.get("items") or []
    if not isinstance(rows, list):
        return False
    for row in rows:
        if not isinstance(row, dict) or row.get("id") != provider_id:
            continue
        if any(row.get(flag) is True for flag in ("configured", "has_api_key", "credential_configured", "has_credential")):
            return True
    return False


def _assert_vault_custody_and_no_plaintext(profile_dir: Path, synthetic_secret: str, streams: dict[str, bytes]) -> dict:
    secret_bytes = synthetic_secret.encode("utf-8")
    vault_path = profile_dir / "credential-vault.age"
    if not vault_path.exists() or vault_path.is_symlink():
        raise CaseFailed("credential-vault-missing-or-symlink")
    info = vault_path.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or (info.st_mode & 0o077):
        raise CaseFailed("credential-vault-unsafe-permissions")
    vault_bytes = vault_path.read_bytes()
    if secret_bytes in vault_bytes:
        raise CaseFailed("credential-plaintext-leak")

    store_path = profile_dir / "store.db"
    if store_path.is_file() and secret_bytes in store_path.read_bytes():
        raise CaseFailed("credential-plaintext-leak")
    for stream_name, data in (streams or {}).items():
        if secret_bytes in data:
            failure = CaseFailed("credential-plaintext-leak")
            failure.observations = {"leaked_stream": stream_name}
            raise failure

    return {
        "vault_sha256": hashlib.sha256(vault_bytes).hexdigest(),
        "vault_bytes": len(vault_bytes),
        "vault_mode": oct(info.st_mode & 0o777),
    }


def _run_credential_preservation(binding: dict) -> tuple[dict, dict[str, bytes]]:
    synthetic_secret = f"pw-synth-recovery-{uuid.uuid4().hex}"
    profile_dir = _profile_dir()

    # Launch 1: store synthetic credential via installed app API and verify encrypted custody.
    app1 = InstalledApp(binding)
    credential_written = False
    try:
        with app1:
            if app1.observations.get("private_api_available") is False:
                raise CaseUnavailable("credential-preservation-requires-private-api-adapter")
            witness1 = interactive_window(app1)
            health1 = app1.request("GET", "/health")
            if health1.get("status") != 200:
                raise CaseFailed("credential-preservation-launch1-engine-unhealthy")
            put_res = app1.request(
                "PUT",
                f"/v1/providers/{CREDENTIAL_PROVIDER_ID}/credential",
                {"api_key": synthetic_secret},
            )
            if put_res.get("status") not in {200, 201, 204}:
                failure = CaseFailed("credential-store-put-failed")
                failure.observations = {"status": put_res.get("status")}
                raise failure
            credential_written = True
            try:
                list1 = app1.request("GET", "/v1/providers")
                if list1.get("status") != 200 or not _provider_is_configured(list1.get("body"), CREDENTIAL_PROVIDER_ID):
                    raise CaseFailed("credential-not-configured-after-put")
                vault_before = _assert_vault_custody_and_no_plaintext(profile_dir, synthetic_secret, app1.streams())
            except Exception:
                try:
                    app1.request("DELETE", f"/v1/providers/{CREDENTIAL_PROVIDER_ID}/credential")
                except Exception:
                    pass
                raise
    finally:
        app1.stop()
    _assert_capture_complete(app1, "credential-preservation-launch1-capture-incomplete")

    # Launch 2: restart in the same profile and verify device credential custody survived cleanly.
    app2 = InstalledApp(binding)
    try:
        with app2:
            if app2.observations.get("private_api_available") is False:
                raise CaseUnavailable("credential-preservation-requires-private-api-adapter")
            try:
                witness2 = interactive_window(app2)
                health2 = app2.request("GET", "/health")
                if health2.get("status") != 200:
                    raise CaseFailed("credential-preservation-launch2-engine-unhealthy")
                list2 = app2.request("GET", "/v1/providers")
                if list2.get("status") != 200 or not _provider_is_configured(list2.get("body"), CREDENTIAL_PROVIDER_ID):
                    raise CaseFailed("credential-not-preserved-across-restart")
                streams = app2.streams()
                vault_after = _assert_vault_custody_and_no_plaintext(profile_dir, synthetic_secret, streams)
            finally:
                if credential_written:
                    try:
                        app2.request("DELETE", f"/v1/providers/{CREDENTIAL_PROVIDER_ID}/credential")
                    except Exception:
                        pass
    finally:
        app2.stop()
    _assert_capture_complete(app2, "credential-preservation-launch2-capture-incomplete")

    observations = {
        "provider_id": CREDENTIAL_PROVIDER_ID,
        "vault_before_restart": vault_before,
        "vault_after_restart": vault_after,
        "plaintext_leaks": 0,
        "launch1_window": witness1,
        "launch2_window": witness2,
        "sub_assertions": {
            "restart_credential_custody": "passed",
            "recovery_point_restore": "unverified",
        },
        "desktop": app2.observations,
    }
    unavailable = CaseUnavailable("recovery-point-restore-not-wired")
    unavailable.observations = observations
    unavailable.streams = streams
    raise unavailable


def execute(binding: dict, capability: str, case: str, root: Path) -> dict:
    if (capability, case) not in CASES:
        return retain(
            binding, capability, case, root, "unverified",
            {"reason": "native-desktop-interaction-driver-required"},
        )
    observations: dict = {}
    streams: dict[str, bytes] | None = None
    try:
        if (capability, case) == ("external-files", "unicode-and-uri-paths"):
            observations, streams = _run_unicode_and_uri_paths(binding)
        else:
            observations, streams = _run_credential_preservation(binding)
        status = "passed"
    except CaseUnavailable as error:
        extra = getattr(error, "observations", {}) or {}
        observations = {
            **extra,
            "error_type": type(error).__name__,
            "reason": str(error),
            "failure_observations": extra,
        }
        streams = getattr(error, "streams", None)
        status = "unverified"
    except (CaseFailed, OSError, ValueError, TypeError) as error:
        extra = getattr(error, "observations", {}) or {}
        observations = {
            "error_type": type(error).__name__,
            "reason": str(error),
            "failure_observations": extra,
        }
        streams = getattr(error, "streams", None)
        status = "failed"
    return retain(binding, capability, case, root, status, observations, streams)
