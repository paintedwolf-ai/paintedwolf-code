"""Observe only the disposable linked checkout through the installed GUI."""
from __future__ import annotations

import time

from ..desktop_ui import DesktopUI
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


def _closed(app):
    with DesktopUI(app) as ui:
        found = False
        for _, window in ui.windows():
            found = True
            for node in [window, *ui.descendants(window)]:
                if node.name == "Crossbar" and node.getRole() == ui.api.ROLE_DIALOG and ui.visible(node):
                    raise CaseFailed("Crossbar unexpectedly opened")
        if not found:
            raise CaseUnavailable("no owned GUI window for Crossbar observation")
    return True


def _confirm(turn, original, draft):
    path = turn.workspace / LINKED_TARGET_REL
    if path.is_symlink() or path.read_bytes() != original.encode():
        raise CaseFailed("file changed on disk during the unsaved edit")
    with _database(turn.app) as db:
        found = rows(db.execute("""
            SELECT d.dirty, d.diverged, d.revision, d.draft=?, d.base_content=?
            FROM editor_documents d JOIN project_roots r ON r.id=d.root_id AND r.project_id=d.project_id
            WHERE d.project_id=? AND r.path=? AND d.path=? LIMIT 2
        """, (draft, original, identifier(turn.observations["project_id"]), str(turn.workspace), LINKED_TARGET_REL)))
    if len(found) > 1:
        raise CaseFailed("ambiguous editor document for the fixture")
    if found and found[0][0:2] == (1, 0) and found[0][3:] == (1, 1):
        return found[0][2]
    return None


def _edit(turn, original, draft, evidence):
    name = f"Contents of {LINKED_TARGET_REL}"
    with DesktopUI(turn.app) as ui:
        ui.click(LINKED_TARGET_REL)
        evidence["source_link_opened"] = True
        ui.fill(ui.api.ROLE_ENTRY, name, draft, allow_keyboard_fallback=True, prefer_keyboard=True, paste=True)
        deadline = time.monotonic() + 30
        while (revision := _confirm(turn, original, draft)) is None:
            if time.monotonic() >= deadline:
                raise CaseUnavailable("unable to observe the exact dirty editor draft")
            turn.app.require_running()
            time.sleep(0.1)
        ui.find(ui.api.ROLE_ENTRY, name)
        evidence.update(dirty_draft_revision=revision, editor_visible=True)
        visible = [node for _, window in ui.windows() for node in ui.descendants(window)
                   if node.getRole() == ui.api.ROLE_PUSH_BUTTON and node.name == "Back to chat" and ui.visible(node)]
        if visible:
            ui.click("Back to chat")


def inspect_checkout(turn, provider, call, evidence, *, edit):
    def command(cmd):
        return call("command", {"command": cmd})
    evidence["catalog_temperature"] = "unverified"
    evidence["crossbar_closed_before"] = _closed(turn.app)
    if edit:
        original = (turn.workspace / LINKED_TARGET_REL).read_text()
        draft = original.replace(LINKED_TARGET_SYMBOL, UNSAVED_DRAFT_SYMBOL)
        if LINKED_TARGET_SYMBOL not in command(COMMANDS[2]) or original == draft:
            raise CaseFailed("did not read the linked fixture before editing")
        _edit(turn, original, draft, evidence)
    verify_search([command(cmd) for cmd in COMMANDS[1:]], edit=edit)
    evidence["coordinator_search"] = True
    if edit:
        drive_worker(turn, provider, evidence, edit=True)
        if _confirm(turn, original, draft) != evidence["dirty_draft_revision"]:
            raise CaseFailed("editor or on-disk version changed during the searches")
        evidence["dirty_revision_preserved"] = True
    evidence["crossbar_closed_after"] = _closed(turn.app)
