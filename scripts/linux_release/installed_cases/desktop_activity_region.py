"""Observe the spinner to the left of the accessible composer activity text."""
from __future__ import annotations

from io import BytesIO
import threading
import time

from .desktop_ui import DesktopUI, retry_inventory
from .provider import ProviderFixture
from .records import CaseUnavailable


def spinner_bounds(app):
    with DesktopUI(app) as ui:
        deadline = time.monotonic() + 12
        observed = []
        while time.monotonic() < deadline:
            regions = []
            observed = []
            try:
                for _, window in ui.windows(deadline):
                    for node in ui.descendants(window, deadline):
                        if node.getRole() != ui.api.ROLE_STATUS_BAR or not ui.visible(node):
                            continue
                        states = node.getState()
                        busy = states.contains(ui.api.STATE_BUSY)
                        observed.append({"busy": busy, "role": int(node.getRole())})
                        if not busy:
                            continue
                        box = node.queryComponent().getExtents(ui.api.DESKTOP_COORDS)
                        text_left = []
                        for child in ui.descendants(node, deadline):
                            try:
                                text = child.queryText()
                            except NotImplementedError:
                                continue
                            if text.characterCount and text.getText(0, 1).isprintable():
                                x, _, width, _ = text.getCharacterExtents(0, ui.api.DESKTOP_COORDS)
                                if width > 0 and box.x < x < box.x + box.width:
                                    text_left.append(x)
                        if text_left and 0 < min(text_left) - box.x <= 2 * box.height:
                            regions.append((box.x, box.y, min(text_left), box.y + box.height))
            except Exception as error:
                if not retry_inventory(app, error):
                    raise
                continue
            if len(regions) == 1:
                return regions[0]
            if len(regions) > 1:
                break
            time.sleep(0.1)
    error = CaseUnavailable("installed-activity-spinner-region-is-missing-or-ambiguous")
    error.observations = {"visible_status_controls": observed}
    raise error


def crop_frame(data, bounds):
    from PIL import Image
    with Image.open(BytesIO(data)) as image:
        x, y, right, bottom = bounds
        if not (0 <= x < right <= image.width and 0 <= y < bottom <= image.height):
            raise CaseUnavailable("installed-activity-spinner-outside-frame")
        result = BytesIO()
        image.crop(bounds).convert("RGB").save(result, format="PNG")
        return result.getvalue()


class HeldGuiCompletion(ProviderFixture):
    """Keep the installed composer thinking until both the screenshot and its witness finish."""

    def __init__(self, calls):
        super().__init__(calls)
        self.received = threading.Event()
        self.release = threading.Event()

    def completion(self, request):
        response = super().completion(request)
        self.received.set()
        if not self.release.wait(timeout=45):
            raise ValueError("installed activity observation exceeded its controlled response deadline")
        return response
