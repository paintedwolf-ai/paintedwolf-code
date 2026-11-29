import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

from grounding.suites.gb09_exploration.live_smoke import _join_provider_usage


class ProviderUsageJoinTests(unittest.TestCase):
    def test_requires_distinct_host_and_reservation_pairs_and_exact_provider_usage(self):
        request = {
            "request": "admitted", "input_tokens": 30, "output_tokens": 12,
            "cached_input_tokens": 2, "charged": 10_260,
        }
        provider = {
            "provider_response_id": "provider-A",
            "usage": {"prompt_tokens": 30, "completion_tokens": 12,
                      "prompt_tokens_details": {"cached_tokens": 2}},
        }
        host = {
            "id": "host-A", "caller": "coordinator", "prompt_tokens": 30, "completion_tokens": 12,
            "status": "reported", "usage_source": "provider",
        }
        with TemporaryDirectory() as directory:
            wire = Path(directory)
            capture = wire / "admitted-usage.json"
            capture.write_text(json.dumps(provider))
            joined, unmatched = _join_provider_usage([host], [request], wire)
            self.assertEqual(unmatched, [])
            self.assertEqual(joined[0]["host_call_id"], "host-A")
            self.assertEqual(joined[0]["reservation_id"], "admitted")
            self.assertEqual(joined[0]["provider_response_id"], "provider-A")
            self.assertEqual(_join_provider_usage([host, {**host, "id": "host-B"}], [request], wire),
                             ([], ["host-A", "host-B"]))
            self.assertEqual(_join_provider_usage([host], [request, {**request, "request": "dup"}], wire),
                             ([], ["host-A"]))
            provider["usage"]["prompt_tokens_details"]["cached_tokens"] = 3
            capture.write_text(json.dumps(provider))
            self.assertEqual(_join_provider_usage([host], [request], wire), ([], ["host-A"]))
