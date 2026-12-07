"""Observe the leading spinner of the accessible busy composer activity line."""
from __future__ import annotations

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
                        # The decorative spinner is aria-hidden. The activity line begins
                        # with the icon; its label and elapsed clock occupy the rest.
                        if 0 < box.height < box.width and "tag:p" in node.getAttributes():
                            regions.append((box.x, box.y, box.x + box.height, box.y + box.height))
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


def settled_spinner_bounds(app):
    deadline = time.monotonic() + 12
    bounds = spinner_bounds(app)
    stable_since = time.monotonic()
    while time.monotonic() < deadline:
        time.sleep(0.2)
        current = spinner_bounds(app)
        if current != bounds:
            bounds, stable_since = current, time.monotonic()
        elif time.monotonic() - stable_since >= 0.8:
            return bounds
    raise CaseUnavailable("installed-activity-spinner-layout-did-not-settle")


def crop_frame(data, bounds):
    from .desktop_a11y_contrast import _decode_png_rgb_grid

    grid = _decode_png_rgb_grid(data)
    if grid is None:
        raise CaseUnavailable("installed-activity-frame-decode-unavailable")
    width, height, pixel = grid
    x, y, right, bottom = bounds
    if not (0 <= x < right <= width and 0 <= y < bottom <= height):
        raise CaseUnavailable("installed-activity-spinner-outside-frame")
    pixels = [pixel((col, row)) for row in range(y, bottom) for col in range(x, right)]
    if all(value == pixels[0] for value in pixels):
        raise CaseUnavailable("installed-activity-indicator-is-blank")
    return pixels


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
