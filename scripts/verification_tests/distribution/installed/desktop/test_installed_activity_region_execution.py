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

    def test_settled_region_restarts_on_movement_and_retains_the_common_square(self):
        origin = (5, 6, 19, 20)
        moved = (8, 9, 25, 26)
        common = (8, 9, 22, 23)
        for end, retained in [(moved, True), ((8, 9, 20, 21), False)]:
            with self.subTest(retained=retained):
                now = [0.0]
                def sleep(seconds):
                    now[0] += seconds
                def sample(_ui, _node):
                    if now[0] == 0:
                        return origin
                    if now[0] < .4:
                        return moved
                    return common
                with patch.object(region, "DesktopUI", return_value=nullcontext(object())), \
                        patch.object(region, "activity_control", return_value=object()), \
                        patch.object(region, "icon_slot", side_effect=sample) as bounds, \
                        patch.object(region.time, "monotonic", side_effect=lambda: now[0]), \
                        patch.object(region.time, "sleep", side_effect=sleep):
                    def observe():
                        with region.settled_spinner(object()) as result:
                            self.assertEqual(result, common)
                            self.assertGreaterEqual(now[0], 1.2)
                            bounds.side_effect = lambda *_: end
                    if retained:
                        observe()
                    else:
                        with self.assertRaisesRegex(CaseUnavailable, "did-not-remain-stable") as caught:
                            observe()
                        self.assertEqual(caught.exception.observations["observed_bounds"][-1], end)

    def test_held_completion_reports_receipt_and_releases_only_after_observation(self):
        fixture = region.HeldGuiCompletion([{"name": "sample", "arguments": {}}])
        request, response = {"model": "sample"}, {"finished": True}
        with patch.object(region.ProviderFixture, "completion", return_value=response) as complete:
            fixture.release.set()
            self.assertIs(fixture.completion(request), response)
            complete.assert_called_once_with(request)
            self.assertTrue(fixture.received.is_set())
            fixture.release.clear()
            with patch.object(fixture.release, "wait", return_value=False) as wait:
                with self.assertRaisesRegex(ValueError, "deadline"):
                    fixture.completion(request)
                wait.assert_called_once_with(timeout=45)
