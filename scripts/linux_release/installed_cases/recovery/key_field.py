"""Write the synthetic key only in its installed provider's selected Settings card."""
from ..desktop_ui import DesktopUI
from ..provider import GUI_API_KEY
from ..records import CaseUnavailable


class RecoveryKeyField(DesktopUI):
    def __init__(self, app, instance):
        super().__init__(app)
        self.instance = instance
        self.selection = None

    def contains(self, root, node):
        for _ in range(32):
            if node is None:
                return False
            if self._same_accessible(root, node):
                return True
            node = node.parent
        return False

    def matches(self, window, card, code, save):
        return (self.contains(window, card) and self.contains(card, code) and self.contains(card, save)
                and self.visible(save) and save.name == "Save key"
                and code.queryText().getText(0, len(self.instance) + 1) == self.instance)

    def windows(self, deadline=None):
        for identity, window in super().windows(deadline):
            if self.selection is not None:
                owner, card, code, save = self.selection
                if owner == identity and self.matches(window, card, code, save):
                    yield identity, card
                continue
            for card in self.descendants(window, deadline):
                if card.getRole() != self.api.ROLE_ARTICLE:
                    continue
                controls = list(self.descendants(card, deadline))
                codes = [node for node in controls if "tag:code" in node.getAttributes()
                         and node.queryText().getText(0, len(self.instance) + 1) == self.instance]
                saves = [node for node in controls if node.getRole() == self.api.ROLE_PUSH_BUTTON
                         and node.name == "Save key" and self.visible(node)]
                if len(codes) == len(saves) == 1:
                    self.selection = identity, card, codes[0], saves[0]
                    yield identity, card

    def save_fixture_key(self, field_name):
        role = self.api.ROLE_PASSWORD_TEXT
        identity, field = self._find_owned(role, field_name)
        reason = self._fill_via_keyboard_fallback(field, GUI_API_KEY, role=role, name=field_name,
                    identity=identity, require_showing=True, dialog_name=None)
        if reason:
            raise CaseUnavailable(f"installed fixture credential input refused: {reason}")
        self.click("Save key")
