"""Disposable Git HTTP endpoint and installed vault entry for a single recipient."""
from __future__ import annotations

from contextlib import contextmanager
import base64
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import hmac
from pathlib import Path
import secrets
import subprocess
import threading
import urllib.parse

from .process import probe_path
from .records import CaseFailed


class CredentialRemote:
    def __init__(self, bare: Path, *, protected: bool):
        self.protected = protected
        self.token = secrets.token_hex(24)
        self.denied = self.authenticated = self.with_authorization = 0
        self.content = {
            "/repo.git/info/refs": (bare / "info/refs").read_bytes(),
            "/repo.git/HEAD": (bare / "HEAD").read_bytes(),
        }

    def __enter__(self):
        fixture = self
        expected = b"Basic " + base64.b64encode(("fixture:" + self.token).encode())

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                data = fixture.content.get(urllib.parse.urlsplit(self.path).path)
                if data is None:
                    self.send_error(404)
                    return
                credentials = self.headers.get_all("Authorization", [])
                valid = len(credentials) == 1 and hmac.compare_digest(credentials[0].encode(), expected)
                if credentials:
                    fixture.with_authorization += 1
                if fixture.protected and not valid:
                    fixture.denied += 1
                    self.send_response(401)
                    self.send_header("WWW-Authenticate", 'Basic realm="Installed Git fixture"')
                    self.end_headers()
                    return
                if valid:
                    fixture.authenticated += 1
                self.send_response(200)
                self.send_header("Content-Type", "text/plain")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, *_):
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.port = self.server.server_port
        self.origin = f"http://127.0.0.1:{self.port}"
        self.url = self.origin + "/repo.git"
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        return self

    def __exit__(self, *_):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join(timeout=3)
        self.token = ""

    def counts(self):
        return {"challenges": self.denied, "authorization_received": self.with_authorization,
                "authorized": self.authenticated}


@contextmanager
def saved_credential(binding, remote):
    # Git with useHttpPath disabled asks the vault for the origin.
    command = [str(probe_path(binding, "pw")), "credentials", "git"]
    def change(args, stdin=b""):
        result = subprocess.run([*command, *args], input=stdin, stdout=subprocess.DEVNULL,
                                stderr=subprocess.DEVNULL, timeout=20, check=False)
        if result.returncode:
            raise CaseFailed("installed vault could not " + args[0] + " the disposable Git credential")
    change(["set", remote.origin, "--username", "fixture"], (remote.token + "\n").encode())
    try:
        yield
    finally:
        change(["remove", remote.origin])
