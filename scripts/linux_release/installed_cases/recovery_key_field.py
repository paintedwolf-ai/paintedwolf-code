"""Write the synthetic key only in its installed provider's selected Settings card."""
from .desktop_ui import DesktopUI
from .provider import GUI_API_KEY
from .records import CaseUnavailable


class RecoveryKeyField(DesktopUI):
    def __init__(self, app, instance):
        super().__init__(app)
        self.instance = instance

    def windows(self, deadline=None):
        for identity, window in super().windows(deadline):
            for card in self.descendants(window, deadline):
                if card.getRole() != self.api.ROLE_ARTICLE:
                    continue
                controls = list(self.descendants(card, deadline))
                has_instance = any("tag:code" in node.getAttributes()
                                   and node.queryText().getText(0, len(self.instance) + 1) == self.instance
                                   for node in controls)
                has_save = any(node.getRole() == self.api.ROLE_PUSH_BUTTON and node.name == "Save key"
                               and self.visible(node) for node in controls)
                if has_instance and has_save:
                    yield identity, card

    def save_fixture_key(self, field_name):
        role = self.api.ROLE_PASSWORD_TEXT
        identity, field = self._find_owned(role, field_name)
        reason = self._fill_via_keyboard_fallback(field, GUI_API_KEY, role=role, name=field_name,
                    identity=identity, require_showing=True, dialog_name=None)
        if reason:
            raise CaseUnavailable(f"installed fixture credential input refused: {reason}")
        self.click("Save key")
