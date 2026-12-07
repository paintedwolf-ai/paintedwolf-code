from contextlib import nullcontext
from io import BytesIO
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import desktop_activity_region as region
from linux_release.installed_cases.records import CaseUnavailable


class InstalledActivityRegionTests(unittest.TestCase):
    def test_crop_rejects_blank_and_outside_regions_and_ignores_adjacent_clock(self):
        from PIL import Image
        image = Image.new("RGB", (60, 20), "white")
        image.putpixel((6, 7), (10, 10, 10))

        def rendered():
            stream = BytesIO()
            image.save(stream, format="PNG")
            return stream.getvalue()

        first = region.crop_frame(rendered(), (0, 0, 20, 20))
        image.putpixel((45, 8), (5, 5, 5))
        self.assertEqual(region.crop_frame(rendered(), (0, 0, 20, 20)), first)
        with self.assertRaisesRegex(CaseUnavailable, "blank"):
            region.crop_frame(rendered(), (20, 0, 40, 20))
        with self.assertRaisesRegex(CaseUnavailable, "outside"):
            region.crop_frame(rendered(), (-1, 0, 19, 20))

    def test_owned_busy_status_uses_leading_icon_slot(self):
        ui = MagicMock()
        window, status, other = MagicMock(), MagicMock(), MagicMock()
        status.getRole.return_value = other.getRole.return_value = ui.api.ROLE_STATUS_BAR
        other.getState().contains.return_value = False
        status.getState().contains.return_value = True
        status.queryComponent().getExtents.return_value = SimpleNamespace(x=200, y=48, width=420, height=18)
        status.getAttributes.return_value = ["tag:p"]
        ui.windows.return_value = [({"pid": 23}, window)]
        ui.descendants.side_effect = lambda node, _: [other, status] if node is window else []
        with patch.object(region, "DesktopUI", return_value=nullcontext(ui)):
            self.assertEqual(region.spinner_bounds(object()), (200, 48, 218, 66))
            ui.windows.assert_called_once()

    def test_rejects_multiple_activity_regions(self):
        ui = MagicMock()
        status = MagicMock()
        status.getRole.return_value = ui.api.ROLE_STATUS_BAR
        status.queryComponent().getExtents.return_value = SimpleNamespace(x=3, y=4, width=180, height=20)
        status.getAttributes.return_value = ["tag:p"]
        window = object()
        ui.windows.return_value = [({"pid": 23}, window)]
        ui.descendants.side_effect = lambda node, _: [status, status] if node is window else [status]
        with patch.object(region, "DesktopUI", return_value=nullcontext(ui)):
            with self.assertRaisesRegex(CaseUnavailable, "ambiguous"):
                region.spinner_bounds(object())
