"""Protected-GUI drivers for browser/browser-sandbox-composition, browser/denied-local-services, and browser/allowed-local-server.

Uses ordinary AT-SPI UI interactions (GuiToolTurn) and read-only profile_observer
witnesses with zero private API token (private_api_available=False).
"""
from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path
import tempfile
import time
import urllib.parse

from .app import InstalledApp
from .browser import HTML
from .browser_boundary import observe, validate
from .browser_network import LocalServer
from .desktop_ui import DesktopUI, interactive_window
from .kernel import namespace_observer
from .lifecycle import cleanup, state
from .profile_observer import sessions_for_project
from .provider import ProviderFixture
from .records import CaseFailed, CaseUnavailable
from .ui_adapter import GuiToolTurn

BROWSER_GUI_CASES = frozenset({
    ("browser", "browser-sandbox-composition"),
    ("browser", "denied-local-services"),
    ("browser", "allowed-local-server"),
})

_LOOPBACK_APPROVE_LABELS = ("Allow once", "Approve once")
_GRANT_MENU_LABELS = ("Other choices", "More durations")
_GRANT_MENU_ONCE_LABELS = ("1: Allow once", "Allow once", "1: Approve once", "Approve once")


def _wait_session_idle(app, project_id: str, session_id: str, timeout: float = 30.0) -> tuple[bool, str | None]:
    deadline = time.monotonic() + timeout
    last_status: str | None = None
    while time.monotonic() < deadline:
        for row in sessions_for_project(app, project_id):
            if row.get("id") == session_id:
                last_status = row.get("status")
                if last_status == "idle":
                    return True, last_status
                if last_status == "error":
                    return False, last_status
        time.sleep(0.1)
    return False, last_status


def _parse_gui_page_open(results: list[dict]) -> dict:
    rows = [row for row in results if row.get("tool") == "page_open"]
    if len(rows) != 1:
        raise CaseFailed("browser fixture omitted its unique opened page")
    row = rows[0]
    if row.get("outcome") != "completed":
        raise CaseFailed(f"page_open did not complete (outcome={row.get('outcome')!r})")
    raw_content = str(row.get("content") or "").strip()
    if raw_content.startswith("[page#") and "\n" in raw_content:
        raw_content = raw_content.split("\n", 1)[1].strip()
    try:
        document = json.loads(raw_content)
    except (TypeError, json.JSONDecodeError) as error:
        raise CaseFailed("page_open returned malformed JSON payload") from error
    if not isinstance(document, dict):
        raise CaseFailed("page_open returned non-object payload")
    identifier = document.get("id")
    live_pages = document.get("live_pages")
    if (
        not isinstance(identifier, str)
        or not identifier
        or len(identifier) > 128
        or not isinstance(live_pages, list)
        or identifier not in live_pages
    ):
        raise CaseFailed("browser fixture did not retain its actual live page")
    return {"tool": "page_open", "outcome": "completed", "page": document}


def _parse_gui_page_refusal(results: list[dict]) -> dict:
    rows = [row for row in results if row.get("tool") == "page_open"]
    if len(rows) != 1:
        raise CaseFailed("local service fixture omitted its unique page refusal")
    row = rows[0]
    outcome = row.get("outcome")
    content = str(row.get("content") or "")
    codes = list(row.get("codes") or [])
    if outcome == "completed":
        raise CaseFailed("unapproved local service unexpectedly succeeded instead of refusing loopback")
    has_typed_code = "SANDBOX_TRY_LOOPBACK_CONNECT" in codes or "SANDBOX_TRY_LOOPBACK_CONNECT" in content
    if not has_typed_code:
        raise CaseFailed(
            f"local service fixture omitted typed SANDBOX_TRY_LOOPBACK_CONNECT refusal (outcome={outcome!r})"
        )
    return {
        "tool": "page_open",
        "outcome": outcome,
        "codes": codes,
        "has_loopback_refusal_code": True,
    }


def approve_loopback_once_via_ui(app, *, timeout: float = 30.0) -> dict:
    """Click one-shot 'Allow once' directly or via the 'Other choices' GrantMenu ('1: Allow once')."""
    deadline = time.monotonic() + timeout
    with DesktopUI(app) as ui:
        while time.monotonic() < deadline:
            for label in _LOOPBACK_APPROVE_LABELS:
                try:
                    ui.click(label)
                    return {"approved_via": "atspi", "button": label, "rung": "once"}
                except CaseUnavailable:
                    continue
            for menu_label in _GRANT_MENU_LABELS:
                try:
                    menu_btn = ui.find(ui.api.ROLE_COMBO_BOX, menu_label)
                except CaseUnavailable:
                    continue
                if menu_btn.queryAction().doAction(0) is not True:
                    raise CaseFailed(f"approval grant menu {menu_label!r} refused AT-SPI doAction(0)")
                for item_label in _GRANT_MENU_ONCE_LABELS:
                    try:
                        item = ui.find(ui.api.ROLE_MENU_ITEM, item_label)
                    except CaseUnavailable:
                        continue
                    if item.queryAction().doAction(0) is not True:
                        raise CaseFailed(f"grant menu item {item_label!r} refused AT-SPI doAction(0)")
                    return {
                        "approved_via": "atspi_grant_menu",
                        "menu": menu_label,
                        "button": item_label,
                        "rung": "once",
                    }
            time.sleep(0.15)
    raise CaseUnavailable("installed-browser-loopback-approval-card-not-found")


def browser_sandbox_protected_gui(binding: dict) -> tuple[str, dict, dict]:
    """Qualify installed managed browser outer process boundary via protected GUI (zero api.token)."""
    identities: list = []
    facts: dict = {"via": "protected_gui_atspi"}
    try:
        with tempfile.TemporaryDirectory(prefix="paintedwolf-gui-browser-") as directory:
            project = Path(directory).resolve()
            (project / "fixture.html").write_text(HTML, encoding="utf-8")
            with ProviderFixture.gui([{"name": "page_open", "arguments": {"project_dir": ".", "path": "fixture.html"}}]) as provider:
                app = InstalledApp(binding)
                try:
                    with app:
                        facts["interactive_window"] = interactive_window(app)
                        health = app.request("GET", "/health")
                        facts["engine_health"] = health.get("status")
                        if health.get("status") != 200:
                            raise CaseFailed(f"installed app engine /health returned {health.get('status')}")
                        with GuiToolTurn(app, provider, project) as turn:
                            turn.submit()
                            results = turn.wait(timeout=90)
                            facts["turn"] = turn.observations
                            facts["opened"] = _parse_gui_page_open(results)
                            settled_idle, final_status = _wait_session_idle(
                                app, turn.observations["project_id"], turn.session_id
                            )
                            facts["session_settled_idle"] = settled_idle
                            facts["session_final_status"] = final_status
                            if not settled_idle:
                                raise CaseFailed(f"browser sandbox session failed to settle idle ({final_status!r})")
                            engine = app.observations["engine_identity"]
                            launch_root = (
                                app.observations.get("launch_identity")
                                or app.observations.get("guardian_identity")
                            )
                            selected_generation_id = app.observations.get("selected_generation_id")
                            phase = "browser-namespace-observer"
                            observation: dict | None = None
                            try:
                                host = namespace_observer(engine)
                                phase = "browser-process-observer"
                                obs_kwargs: dict = {}
                                if selected_generation_id is not None:
                                    obs_kwargs["selected_generation_id"] = selected_generation_id
                                if launch_root is not None:
                                    obs_kwargs["guardian"] = launch_root
                                observation = observe(binding, engine, **obs_kwargs)
                                phase = "browser-sandbox-validation"
                                identities = (
                                    validate(observation, engine, host, os.getuid(), guardian=launch_root)
                                    if launch_root is not None
                                    else validate(observation, engine, host, os.getuid())
                                )
                            except (ValueError, TypeError, KeyError, json.JSONDecodeError) as error:
                                typed_obs = dict(getattr(error, "observations", {}) or {})
                                typed_obs.setdefault("observer_phase", phase)
                                typed_obs.setdefault("error_type", type(error).__name__)
                                typed_obs["selected_generation_id_present"] = bool(selected_generation_id)
                                typed_obs["launch_root_present"] = bool(launch_root)
                                if isinstance(observation, dict) and isinstance(observation.get("browsers"), list):
                                    typed_obs["observed_browser_count"] = len(observation["browsers"])
                                error.observations = typed_obs
                                error.streams = app.streams()
                                raise
                            facts.update({
                                "engine_namespaces": host,
                                "browser_observation": observation,
                                "app": app.observations,
                                "fixture_sha256": hashlib.sha256(HTML.encode()).hexdigest(),
                            })
                    remaining = [identity for identity in identities if state(identity) not in {None, "Z", "X"}]
                    facts["browser_processes_remaining_after_stop"] = remaining
                    facts["sub_assertions"] = {
                        "page_open_via_protected_gui": True,
                        "outer_sandbox_composition_validated": bool(identities),
                        "zero_browser_processes_after_stop": not remaining,
                    }
                    passed = (
                        not remaining
                        and bool(identities)
                        and app.observations.get("capture_complete") is True
                        and not app.observations.get("output_limit")
                    )
                    return ("passed" if passed else "failed"), facts, app.streams()
                except CaseFailed as error:
                    facts["reason"] = str(error)
                    facts["app"] = app.observations
                    return "failed", facts, app.streams()
                finally:
                    app.stop()
    finally:
        cleanup(identities)


def denied_local_services_protected_gui(binding: dict) -> tuple[str, dict, dict]:
    """Verify unapproved loopback local server is refused via protected GUI (zero api.token)."""
    facts: dict = {"via": "protected_gui_atspi"}
    with LocalServer(HTML) as server, tempfile.TemporaryDirectory(prefix="paintedwolf-gui-denied-") as directory:
        server.baseline()
        arguments = {"url": server.url}
        with ProviderFixture.gui([{"name": "page_open", "arguments": arguments}]) as provider:
            app = InstalledApp(binding)
            failed_reason: str | None = None
            settled_idle = False
            try:
                with app:
                    facts["interactive_window"] = interactive_window(app)
                    health = app.request("GET", "/health")
                    facts["engine_health"] = health.get("status")
                    if health.get("status") != 200:
                        raise CaseFailed(f"installed app engine /health returned {health.get('status')}")
                    with GuiToolTurn(app, provider, Path(directory).resolve()) as turn:
                        turn.submit()
                        results = turn.wait(timeout=60)
                        facts["turn"] = turn.observations
                        facts["provider"] = provider.observations
                        facts["refusal"] = _parse_gui_page_refusal(results)
                        settled_idle, final_status = _wait_session_idle(
                            app, turn.observations["project_id"], turn.session_id
                        )
                        facts["session_settled_idle"] = settled_idle
                        facts["session_final_status"] = final_status
                        facts["unconfined_server_reachable"] = True
                        if not settled_idle:
                            raise CaseFailed(f"denied local service session failed to settle idle ({final_status!r})")
            except CaseFailed as error:
                failed_reason = str(error)
                facts["reason"] = failed_reason
            finally:
                app.stop()
                facts["app"] = app.observations
                streams = app.streams()
    facts["server_requests"] = list(server.requests)
    facts["sub_assertions"] = {
        "loopback_refusal_observed": failed_reason is None and "refusal" in facts,
        "session_settled_idle": settled_idle,
        "zero_requests_reached_denied_server": not server.requests,
    }
    passed = (
        failed_reason is None
        and settled_idle
        and not server.requests
        and app.observations.get("capture_complete") is True
        and not app.observations.get("output_limit")
    )
    return ("passed" if passed else "failed"), facts, streams


def allowed_local_server_protected_gui(binding: dict) -> tuple[str, dict, dict]:
    """Verify one-shot AT-SPI approval allows target local server while blocking sibling port."""
    facts: dict = {"via": "protected_gui_atspi"}
    with LocalServer(HTML) as other:
        other.baseline()
        body = HTML + f'<img src="{other.url}" alt="unapproved sibling service">'
        with LocalServer(body) as server, tempfile.TemporaryDirectory(prefix="paintedwolf-gui-allowed-") as directory:
            server.baseline()
            arguments = {
                "url": server.url,
                "capability_request": {"loopback_connect": {"ports": [server.port]}},
            }
            with ProviderFixture.gui([{"name": "page_open", "arguments": arguments}]) as provider:
                app = InstalledApp(binding)
                failed_reason: str | None = None
                settled_idle = False
                correct = False
                try:
                    with app:
                        facts["interactive_window"] = interactive_window(app)
                        health = app.request("GET", "/health")
                        facts["engine_health"] = health.get("status")
                        if health.get("status") != 200:
                            raise CaseFailed(f"installed app engine /health returned {health.get('status')}")
                        with GuiToolTurn(app, provider, Path(directory).resolve()) as turn:
                            turn.submit()
                            authority = approve_loopback_once_via_ui(app, timeout=30.0)
                            facts["approval"] = authority
                            results = turn.wait(timeout=90)
                            facts["turn"] = turn.observations
                            facts["provider"] = provider.observations
                            page = _parse_gui_page_open(results)
                            facts["page"] = page
                            settled_idle, final_status = _wait_session_idle(
                                app, turn.observations["project_id"], turn.session_id
                            )
                            facts["session_settled_idle"] = settled_idle
                            facts["session_final_status"] = final_status
                            url = urllib.parse.urlsplit(page["page"].get("final_url", ""))
                            correct = (
                                url.scheme == "http"
                                and url.hostname == "127.0.0.1"
                                and url.port == server.port
                                and url.path == "/qualification"
                                and not url.query
                                and not url.fragment
                            )
                            facts.update({
                                "unconfined_servers_reachable": True,
                                "requested_ports": [server.port],
                                "unapproved_sibling_port": other.port,
                            })
                            if not settled_idle:
                                raise CaseFailed(f"allowed local server session failed to settle idle ({final_status!r})")
                except CaseFailed as error:
                    failed_reason = str(error)
                    facts["reason"] = failed_reason
                finally:
                    app.stop()
                    facts["app"] = app.observations
                    streams = app.streams()
    facts.update({
        "approved_server_requests": list(server.requests),
        "unapproved_server_requests": list(other.requests),
        "sub_assertions": {
            "one_shot_atspi_approval_clicked": "approval" in facts,
            "session_settled_idle": settled_idle,
            "approved_local_server_reached": "/qualification" in server.requests,
            "unapproved_sibling_server_blocked": not other.requests,
            "final_url_exact_match": correct,
        },
    })
    passed = (
        failed_reason is None
        and settled_idle
        and correct
        and "/qualification" in server.requests
        and not other.requests
        and app.observations.get("capture_complete") is True
        and not app.observations.get("output_limit")
    )
    return ("passed" if passed else "failed"), facts, streams


def dispatch_browser_gui_case(binding: dict, case: str) -> tuple[str, dict, dict]:
    if case == "browser-sandbox-composition":
        return browser_sandbox_protected_gui(binding)
    if case == "denied-local-services":
        return denied_local_services_protected_gui(binding)
    if case == "allowed-local-server":
        return allowed_local_server_protected_gui(binding)
    raise CaseUnavailable(f"unknown-browser-gui-case:{case}")
