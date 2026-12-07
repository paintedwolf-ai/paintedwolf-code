from contextlib import nullcontext
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import desktop_activity_region as region
from linux_release.installed_cases.records import CaseUnavailable


class InstalledActivityRegionTests(unittest.TestCase):
    def test_owned_busy_status_uses_edge_of_visible_text(self):
        ui = MagicMock()
        window, status, other, label = MagicMock(), MagicMock(), MagicMock(), MagicMock()
        status.getRole.return_value = other.getRole.return_value = ui.api.ROLE_STATUS_BAR
        other.getState().contains.return_value = False
        status.getState().contains.return_value = True
        status.queryComponent().getExtents.return_value = SimpleNamespace(x=200, y=48, width=420, height=18)
        status.queryText.side_effect = NotImplementedError
        label.queryText.return_value.characterCount = 7
        label.queryText.return_value.getText.return_value = "W"
        label.queryText.return_value.getCharacterExtents.return_value = (222, 50, 8, 14)
        ui.windows.return_value = [({"pid": 23}, window)]
        ui.descendants.side_effect = lambda node, _: [other, status] if node is window else [status, label]
        with patch.object(region, "DesktopUI", return_value=nullcontext(ui)):
            self.assertEqual(region.spinner_bounds(object()), (200, 48, 222, 66))
            ui.windows.assert_called_once()

    def test_rejects_multiple_activity_regions(self):
        ui = MagicMock()
        status = MagicMock()
        status.getRole.return_value = ui.api.ROLE_STATUS_BAR
        status.queryComponent().getExtents.return_value = SimpleNamespace(x=3, y=4, width=180, height=20)
        status.queryText.return_value.getText.return_value = "T"
        status.queryText.return_value.getCharacterExtents.return_value = (15, 4, 10, 19)
        window = object()
        ui.windows.return_value = [({"pid": 23}, window)]
        ui.descendants.side_effect = lambda node, _: [status, status] if node is window else [status]
        with patch.object(region, "DesktopUI", return_value=nullcontext(ui)):
            with self.assertRaisesRegex(CaseUnavailable, "ambiguous"):
                region.spinner_bounds(object())
