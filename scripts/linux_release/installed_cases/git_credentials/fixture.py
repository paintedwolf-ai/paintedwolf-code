"""Disposable Git HTTP endpoint and installed vault entry for a single recipient."""
from __future__ import annotations

from contextlib import contextmanager
import base64
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import hmac
import os
from pathlib import Path
import secrets
import shlex
import subprocess
import threading
import tempfile
import urllib.parse

from ..records import CaseFailed


class CredentialRemote:
    def __init__(self, bare: Path, *, protected: bool):
        self.protected = protected
        self.token = secrets.token_hex(24)
        self.requests = self.denied = self.authenticated = self.with_authorization = 0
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
                fixture.requests += 1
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
        return {"requests": self.requests, "challenges": self.denied, "authorization_received": self.with_authorization,
                "authorized": self.authenticated}


@contextmanager
def saved_credential(home, remote):
    # A real URL-scoped user helper keeps the synthetic password in a private
    # credential-cache process. The protected app performs its normal lookup.
    config = home / ".gitconfig"
    with tempfile.TemporaryDirectory(prefix=".pw-git-", dir=home) as directory:
        socket = str(Path(directory) / "cache")
        cache = ["/usr/bin/git", "credential-cache", "--socket", socket]
        helper = "!exec /usr/bin/git credential-cache --socket " + shlex.quote(socket)
        credential = (f"protocol=http\nhost=127.0.0.1:{remote.port}\n"
                      f"username=fixture\npassword={remote.token}\n\n").encode()
        try:
            descriptor = os.open(config, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        except FileExistsError as error:
            raise CaseFailed("Git credential fixture requires a disposable account with no existing .gitconfig") from error
        with os.fdopen(descriptor, "w") as stream:
            identity = os.fstat(stream.fileno())
            try:
                stream.write(f'[credential "{remote.origin}"]\n\thelper = ' + helper + '\n')
                stream.flush()
                result = subprocess.run([*cache, "store"], input=credential, stdout=subprocess.DEVNULL,
                                        stderr=subprocess.DEVNULL, timeout=10, check=False)
                if result.returncode:
                    raise CaseFailed("could not seed the disposable Git cache helper")
                yield
            finally:
                try:
                    subprocess.run([*cache, "exit"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                   timeout=10, check=True)
                finally:
                    if os.path.samestat(identity, config.lstat()):
                        config.unlink()
