"""Observe the leading spinner of the accessible busy composer activity line."""
from __future__ import annotations

from contextlib import contextmanager
import threading
import time

from ..desktop_ui import DesktopUI, retry_inventory
from ..provider import ProviderFixture
from ..records import CaseUnavailable


def activity_control(ui):
    deadline = time.monotonic() + 12
    observed = []
    while time.monotonic() < deadline:
        controls = []
        observed = []
        try:
            for _, window in ui.windows(deadline):
                for node in ui.descendants(window, deadline):
                    if node.getRole() != ui.api.ROLE_STATUS_BAR or not ui.visible(node):
                        continue
                    busy = node.getState().contains(ui.api.STATE_BUSY)
                    observed.append({"busy": busy, "role": int(node.getRole())})
                    if busy and "tag:p" in node.getAttributes():
                        controls.append(node)
        except Exception as error:
            if not retry_inventory(ui.app, error):
                raise
            continue
        if len(controls) == 1:
            return controls[0]
        if len(controls) > 1:
            break
        time.sleep(0.1)
    error = CaseUnavailable("installed-activity-spinner-region-is-missing-or-ambiguous")
    error.observations = {"visible_status_controls": observed}
    raise error


def icon_slot(ui, node):
    if not ui.visible(node) or not node.getState().contains(ui.api.STATE_BUSY):
        raise CaseUnavailable("installed-activity-indicator-lost-its-busy-state")
    box = node.queryComponent().getExtents(ui.api.DESKTOP_COORDS)
    if not 0 < box.height < box.width:
        raise CaseUnavailable("installed-activity-indicator-has-no-rendered-line")
    # The decorative spinner occupies the leading square of the busy line.
    return (box.x, box.y, box.x + box.height, box.y + box.height)


@contextmanager
def settled_spinner(app):
    with DesktopUI(app) as ui:
        node = activity_control(ui)
        bounds = icon_slot(ui, node)
        history = [bounds]
        stable_since = time.monotonic()
        deadline = stable_since + 12
        while time.monotonic() < deadline:
            time.sleep(0.2)
            current = icon_slot(ui, node)
            if current[:2] != bounds[:2]:
                bounds, stable_since = current, time.monotonic()
                history.append(bounds)
                continue
            # WebKit includes the rotating decoration in the accessible line's
            # extents. Sample the intersection anchored to its fixed origin.
            bounds = (*bounds[:2], min(bounds[2], current[2]), min(bounds[3], current[3]))
            if time.monotonic() - stable_since >= 1:
                yield bounds
                final_bounds = icon_slot(ui, node)
                if (final_bounds[:2] == bounds[:2] and final_bounds[2] >= bounds[2]
                        and final_bounds[3] >= bounds[3]):
                    return
                history.extend([bounds, final_bounds])
                break
    error = CaseUnavailable("installed-activity-spinner-layout-did-not-remain-stable")
    error.observations = {"observed_bounds": history}
    raise error


def crop_frame(data, bounds):
    from .contrast import _decode_png_rgb_grid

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
