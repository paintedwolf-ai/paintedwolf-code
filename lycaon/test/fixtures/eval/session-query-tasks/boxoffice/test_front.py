import unittest

from front import counter, events, garage, kiosk, phone, web


class FrontTests(unittest.TestCase):
    def test_each_desk_answers(self):
        for desk in (counter.sell, phone.call_in, kiosk.tap, web.order):
            self.assertIn("A1", desk("A1", "Noor"))

    def test_parking_and_events(self):
        self.assertEqual(garage.park(4, "KX71"), "garage: bay 4 held for KX71")
        self.assertEqual(events.event_for("A1"), {"event": "reserve", "seat": "A1"})
        self.assertEqual(events.join(["Noor", "Ida"]), [1, 2])


if __name__ == "__main__":
    unittest.main()
