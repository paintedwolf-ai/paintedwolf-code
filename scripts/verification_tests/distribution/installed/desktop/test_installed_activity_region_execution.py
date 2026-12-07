from contextlib import nullcontext
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases.accessibility import activity as region
from linux_release.installed_cases.records import CaseUnavailable


class InstalledActivityRegionTests(unittest.TestCase):
    def test_crop_rejects_blank_and_outside_regions_and_excludes_clock(self):
        painted = {(7, 8): (100, 100, 100)}
        grid = (60, 20, lambda xy: painted.get(xy, (255, 255, 255)))
        with patch("linux_release.installed_cases.accessibility.contrast._decode_png_rgb_grid", return_value=grid):
            before = region.crop_frame(b"root frame", (0, 0, 20, 20))
            painted[(43, 9)] = (185, 185, 185)
            self.assertEqual(region.crop_frame(b"root frame", (0, 0, 20, 20)), before)
            with self.assertRaisesRegex(CaseUnavailable, "blank"):
                region.crop_frame(b"root frame", (20, 0, 40, 20))
            with self.assertRaisesRegex(CaseUnavailable, "outside"):
                region.crop_frame(b"root frame", (-1, 0, 19, 20))
        with patch("linux_release.installed_cases.accessibility.contrast._decode_png_rgb_grid", return_value=None):
            with self.assertRaisesRegex(CaseUnavailable, "decode-unavailable"):
                region.crop_frame(b"root frame", (0, 0, 20, 20))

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
            control = region.activity_control(ui)
            self.assertEqual(region.icon_slot(ui, control), (200, 48, 218, 66))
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
                region.activity_control(ui)

    def test_settled_spinner_tracks_one_node_and_intersects_rotating_bounds(self):
        for final_x in (200, 201):
            with self.subTest(final_x=final_x):
                app, ui, busy = MagicMock(), MagicMock(), MagicMock()
                busy.getState().contains.return_value = True
                extents = busy.queryComponent().getExtents
                extents.side_effect = [
                    SimpleNamespace(x=x, y=48, width=420, height=height)
                    for x, height in ((210, 24), (200, 20), (200, 18), (final_x, 22))
                ]
                expected = (nullcontext() if final_x == 200 else
                            self.assertRaisesRegex(CaseUnavailable, "did-not-remain-stable"))
                with (
                    patch.object(region, "DesktopUI", return_value=nullcontext(ui)),
                    patch.object(region, "activity_control", return_value=busy) as control,
                    patch.object(region.time, "monotonic", side_effect=[0.0, 0.1, 0.2, 0.3, 1.3]),
                    patch.object(region.time, "sleep"),
                    expected,
                ):
                    with region.settled_spinner(app) as bounds:
                        self.assertEqual(bounds, (200, 48, 218, 66))
                control.assert_called_once_with(ui)
                self.assertEqual(extents.call_count, 4)

    def test_provider_announces_the_held_response_and_requires_release(self):
        provider = region.HeldGuiCompletion([{"name": "command", "arguments": {"command": "pwd"}}])
        response = {"choices": []}

        def wait_for_release(*, timeout):
            self.assertTrue(provider.received.is_set())
            self.assertEqual(timeout, 45)
            return provider.release.is_set()

        with (
            patch.object(region.ProviderFixture, "completion", return_value=response),
            patch.object(provider.release, "wait", side_effect=wait_for_release),
        ):
            with self.assertRaisesRegex(ValueError, "response deadline"):
                provider.completion({})
            provider.release.set()
            self.assertIs(provider.completion({}), response)
