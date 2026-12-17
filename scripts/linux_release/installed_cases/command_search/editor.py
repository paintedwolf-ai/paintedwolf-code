"""Observe only the disposable linked checkout through the installed GUI."""
from __future__ import annotations

import hashlib
import shutil
import subprocess
import time

from ..desktop_ui import DesktopUI, retry_inventory
from ..profile_observer import _database, identifier, rows
from ..records import CaseFailed, CaseUnavailable
from .fixture import LINKED_TARGET_REL, LINKED_TARGET_SYMBOL, UNSAVED_DRAFT_SYMBOL
from .worker import COMMANDS, Delegation, drive_worker, verify_search

CASE_DRAFT = "a10-visible-draft-checkout"
CASE_FRESH = "a10-first-use-checkout"


class DraftDelegation(Delegation):
    """A grounded source link opens the fixture in Files with a return to chat."""
    def completion(self, request):
        response = super().completion(request)
        message = response["choices"][0]["message"]
        if (not self.delegating and request.get("tools") and not message.get("tool_calls")
                and self.calls[0]["arguments"].get("command") == COMMANDS[2]):
            message["content"] = f"The source file is `{LINKED_TARGET_REL}`."
        return response


def _crossbar(ui):
    for _ in range(3):
        try:
            return _sample(ui)
        except Exception as error:
            if not retry_inventory(ui.app, error):
                raise
    raise CaseUnavailable("Crossbar observation lost the accessibility inventory")


def _sample(ui):
    frame = None
    opened = False
    for identity, window in ui.windows():
        if frame is not None and identity != frame:
            raise CaseUnavailable("ambiguous owned GUI frame")
        frame = identity
        for node in [window, *ui.descendants(window)]:
            if node.name == "Crossbar" and node.getRole() == ui.api.ROLE_DIALOG and ui.visible(node):
                opened = True
    if frame is None:
        raise CaseUnavailable("no owned GUI window for Crossbar observation")
    return frame, opened


def _closed(app):
    with DesktopUI(app) as ui:
        if _crossbar(ui)[1]:
            raise CaseFailed("Crossbar unexpectedly opened")
    return True


def crossbar_control(app, evidence):
    # Only open the palette AFTER first-use searches. Observe both transitions
    # with the same owned-frame detector used for the preceding closed samples.
    with DesktopUI(app) as ui:
        frame, opened = _crossbar(ui)
        if opened:
            raise CaseFailed("Crossbar was open at the end of the search")
        env = ui._x11_session_env()
        tool = shutil.which("xdotool")
        if not env or not tool:
            raise CaseUnavailable("Crossbar control requires the owned X11 input surface")
        window = ui._active_x11_window(env, tool)
        for key, expected in (("ctrl+o", True), ("Escape", False)):
            if not ui._x11_window_is_owned_active(env, tool, window, frame):
                raise CaseUnavailable("owned GUI focus lost before Crossbar control")
            try:
                subprocess.run([tool, "key", "--clearmodifiers", key], env=env, check=True, capture_output=True, timeout=10)
            except (OSError, subprocess.SubprocessError):
                raise CaseUnavailable("Crossbar keyboard control unavailable") from None
            deadline = time.monotonic() + 10
            while True:
                observed_frame, observed = _crossbar(ui)
                if observed_frame != frame:
                    raise CaseUnavailable("Crossbar control changed GUI owner")
                if observed == expected:
                    break
                if time.monotonic() >= deadline:
                    raise CaseUnavailable("Crossbar control could not observe the requested transition")
                time.sleep(0.1)
            evidence["crossbar_observed_open" if expected else "crossbar_observed_dismissal"] = True
        evidence["crossbar_closed_after"] = True


def _confirm(turn, original, observed=None):
    """Return the dirty revision whose saved base is the unchanged file; record the row facts seen.

    The product seals draft and base text at rest, so only its plaintext row facts are read here.
    """
    path = turn.workspace / LINKED_TARGET_REL
    if path.is_symlink() or path.read_bytes() != original.encode():
        raise CaseFailed("file changed on disk during the unsaved edit")
    base_sha256 = hashlib.sha256(original.encode()).hexdigest()
    with _database(turn.app) as db:
        found = rows(db.execute("""
            SELECT d.dirty, d.diverged, d.revision, d.base_sha256=?
            FROM editor_documents d JOIN project_roots r ON r.id=d.root_id AND r.project_id=d.project_id
            WHERE d.project_id=? AND r.path=? AND d.path=? LIMIT 2
        """, (base_sha256, identifier(turn.observations["project_id"]), str(turn.workspace), LINKED_TARGET_REL)))
    if observed is not None:
        observed.clear()
        observed.update(rows=len(found))
        if len(found) == 1:
            dirty, diverged, revision, base_matches = found[0]
            observed.update(dirty=dirty, diverged=diverged, revision_present=revision is not None,
                            base_matches=base_matches)
    if len(found) > 1:
        raise CaseFailed("ambiguous editor document for the fixture")
    if found and found[0][0:2] == (1, 0) and found[0][2] is not None and found[0][3] == 1:
        return found[0][2]
    return None


def _editor_text(ui, role, name, draft, observed):
    """Whether the owned editor's accessible text is exactly the draft."""
    try:
        text = ui.find(role, name).queryText()
        count = text.characterCount
        value = text.getText(0, count) if type(count) is int and 0 <= count <= 65536 else None
    except Exception as error:
        if not retry_inventory(ui.app, error):
            raise
        value = None
    observed.update(editor_text_length=None if value is None else len(value), expected_draft_length=len(draft))
    # A line editor may expose its trailing empty line without the final newline.
    matches = value is not None and (value == draft or (draft.endswith("\n") and value + "\n" == draft))
    observed["editor_text_matches"] = matches
    return matches


def _editor_role(ui, name):
    deadline = time.monotonic() + 15
    roles = {getattr(ui.api, role, None) for role in ("ROLE_ENTRY", "ROLE_TEXT", "ROLE_DOCUMENT_TEXT")}
    while True:
        try:
            matches = [node for _, window in ui.windows(deadline) for node in ui.descendants(window, deadline)
                       if node.name == name and ui.visible(node)]
            if len(matches) > 1:
                raise CaseFailed("ambiguous installed editor")
            if matches:
                role = matches[0].getRole()
                if role is not None and role in roles and matches[0].getState().contains(ui.api.STATE_EDITABLE):
                    return role
        except Exception as error:
            if not retry_inventory(ui.app, error):
                raise
        if time.monotonic() >= deadline:
            raise CaseUnavailable("owned editable fixture control unavailable")
        ui.app.require_running()
        time.sleep(0.1)


def _edit(turn, original, draft, evidence):
    name = f"Contents of {LINKED_TARGET_REL}"
    with DesktopUI(turn.app) as ui:
        evidence["stage"] = "source_link"
        ui.click(LINKED_TARGET_REL)
        evidence["source_link_opened"] = True
        evidence["stage"] = "editor_discovery"
        role = _editor_role(ui, name)
        evidence.update(stage="editor_fill", editor_role=int(role))
        ui.fill(role, name, draft, allow_keyboard_fallback=True, prefer_keyboard=True, paste=True)
        evidence["stage"] = "draft_confirmation"
        deadline = time.monotonic() + 30
        observed = evidence["draft_row"] = {}
        while True:
            revision = _confirm(turn, original, observed)
            if revision is not None and _editor_text(ui, role, name, draft, observed):
                break
            if time.monotonic() >= deadline:
                raise CaseUnavailable("unable to observe the exact dirty editor draft")
            turn.app.require_running()
            time.sleep(0.1)
        evidence.update(dirty_draft_revision=revision, editor_visible=True)
        visible = [node for _, window in ui.windows() for node in ui.descendants(window)
                   if node.getRole() == ui.api.ROLE_PUSH_BUTTON and node.name == "Back to chat" and ui.visible(node)]
        if visible:
            ui.click("Back to chat")


def inspect_checkout(turn, provider, call, evidence, *, edit):
    def command(cmd):
        return call("command", {"command": cmd})
    evidence["catalog_temperature"] = "unverified"
    evidence["stage"] = "crossbar_before"
    evidence["crossbar_closed_before"] = _closed(turn.app)
    if edit:
        original = (turn.workspace / LINKED_TARGET_REL).read_text()
        draft = original.replace(LINKED_TARGET_SYMBOL, UNSAVED_DRAFT_SYMBOL)
        if LINKED_TARGET_SYMBOL not in command(COMMANDS[2]) or original == draft:
            raise CaseFailed("did not read the linked fixture before editing")
        _edit(turn, original, draft, evidence)
    evidence["stage"] = "coordinator_search"
    verify_search([command(cmd) for cmd in COMMANDS[1:]], edit=edit)
    evidence["coordinator_search"] = True
    if edit:
        drive_worker(turn, provider, evidence, edit=True)
        if _confirm(turn, original) != evidence["dirty_draft_revision"]:
            raise CaseFailed("editor or on-disk version changed during the searches")
        evidence["dirty_revision_preserved"] = True
    evidence["stage"] = "crossbar_control"
    crossbar_control(turn.app, evidence)
    evidence["stage"] = "verified"
