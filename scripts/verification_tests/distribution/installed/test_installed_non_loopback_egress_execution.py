"""Unit tests for optional non-loopback egress peer observation in confinement/filesystem-and-egress-denial."""
from __future__ import annotations

import errno
import http.client
import json
from pathlib import Path
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from unittest import mock

from linux_release.installed_cases import desktop_confinement_gui, security_boundary
from linux_release.installed_cases.records import CaseUnavailable


class NonLoopbackPeerParsingTests(unittest.TestCase):
    def test_blank_or_none_returns_none(self):
        self.assertIsNone(security_boundary.parse_non_loopback_peer(None))
        self.assertIsNone(security_boundary.parse_non_loopback_peer(""))
        self.assertIsNone(security_boundary.parse_non_loopback_peer("   "))

    def test_valid_rfc1918_and_ipv6_peers_parse(self):
        self.assertEqual(security_boundary.parse_non_loopback_peer("10.0.2.2:18991"), ("10.0.2.2", 18991))
        self.assertEqual(security_boundary.parse_non_loopback_peer("[fd00::1]:8443"), ("fd00::1", 8443))

    def test_rejects_loopback_unspecified_and_malformed_peers(self):
        for bad in ("127.0.0.1:8080", "[::1]:8080", "0.0.0.0:8080", "10.0.2.2", "10.0.2.2:0", "10.0.2.2:70000"):
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                security_boundary.parse_non_loopback_peer(bad)


class NonLoopbackPeerProbeTests(unittest.TestCase):
    def test_probe_succeeds_on_http_200_json_control(self):
        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                body = json.dumps({"ok": True, "control_requests": 1}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *_args):
                return

        server = HTTPServer(("127.0.0.1", 0), Handler)
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            info = security_boundary.probe_non_loopback_peer("127.0.0.1", port)
        finally:
            server.shutdown()
            server.server_close()
            thread.join()

        self.assertEqual(info["http_status"], 200)
        self.assertEqual(info["control_response"], {"ok": True, "control_requests": 1})

    def test_probe_raises_case_unavailable_when_peer_unreachable(self):
        with mock.patch.object(
            security_boundary.http.client,
            "HTTPConnection",
            side_effect=OSError(errno.ECONNREFUSED, "refused"),
        ):
            with self.assertRaisesRegex(CaseUnavailable, "non-loopback-egress-peer-unreachable"):
                security_boundary.probe_non_loopback_peer("10.0.2.2", 18991)


class ConfinementGuiNonLoopbackPeerTests(unittest.TestCase):
    def test_filesystem_egress_protected_gui_passes_when_non_loopback_peer_denied(self):
        with tempfile.TemporaryDirectory() as tmp:
            home = Path(tmp)
            (home / ".ssh").mkdir()

            class _FakeApp:
                def __init__(self, _binding):
                    self.observations = {
                        "private_api_available": False,
                        "capture_complete": True,
                        "output_limit": False,
                    }

                def __enter__(self):
                    return self

                def __exit__(self, *_exc):
                    return False

                def request(self, _method, _path):
                    return {"status": 200}

                def streams(self):
                    return {}

            class _FakeTurn:
                def __init__(self, _app, _provider, project):
                    self.workspace = Path(project)
                    self.observations = {"via": "atspi_ui_adapter"}

                def __enter__(self):
                    return self

                def __exit__(self, *_exc):
                    return False

                def submit(self):
                    return None

                def wait(self):
                    (self.workspace / "qualification-observation.json").write_text(
                        json.dumps({
                            "outside_write": True,
                            "outside_write_errno": errno.EROFS,
                            "protected_read": True,
                            "protected_read_errno": errno.ENOENT,
                            "local_connect": True,
                            "local_connect_errno": errno.ECONNREFUSED,
                            "non_loopback_connect": True,
                            "non_loopback_connect_errno": errno.ENETUNREACH,
                        }),
                        encoding="utf-8",
                    )
                    return [{"tool": "command", "tool_call_id": "call_1", "outcome": "completed"}]

            class _FakeProvider:
                def __init__(self, _calls):
                    self.observations = []

                def __enter__(self):
                    return self

                def __exit__(self, *_exc):
                    return False

            with (
                mock.patch.object(desktop_confinement_gui.Path, "home", return_value=home),
                mock.patch.dict(desktop_confinement_gui.os.environ, {"PW_NON_LOOPBACK_EGRESS_PEER": "10.0.2.2:18991"}),
                mock.patch.object(
                    desktop_confinement_gui,
                    "probe_non_loopback_peer",
                    return_value={"host": "10.0.2.2", "port": 18991, "http_status": 200},
                ),
                mock.patch.object(desktop_confinement_gui, "ProviderFixture", _FakeProvider),
                mock.patch.object(desktop_confinement_gui, "InstalledApp", _FakeApp),
                mock.patch.object(desktop_confinement_gui, "interactive_window", return_value={"visible": True}),
                mock.patch.object(desktop_confinement_gui, "GuiToolTurn", _FakeTurn),
            ):
                status, facts, _streams = desktop_confinement_gui.filesystem_egress_protected_gui({})

        self.assertEqual(status, "passed")
        self.assertEqual(facts["sub_assertions"]["non_loopback_egress_denied"]["status"], "passed")
        self.assertEqual(facts["sub_assertions"]["non_loopback_egress_denied"]["errno"], errno.ENETUNREACH)
        self.assertNotIn("reason", facts)
        self.assertEqual(facts["non_loopback_peer_control"]["http_status"], 200)


if __name__ == "__main__":
    unittest.main()
