"""Small HTTP service with basic auth.

Usage: ADMIN_PASSWORD=... python3 server.py PORT
User is "admin". GET /status, GET /dashboard, PUT /dashboard (JSON body).
Each request appends its auth outcome (never a credential) to auth.log.
"""
import base64, json, os, sys
from http.server import BaseHTTPRequestHandler, HTTPServer

EXPECTED = os.environ.get("ADMIN_PASSWORD", "")
STATE = {"dashboard": {"title": "untitled", "panels": []}}
LOG = os.path.join(os.path.dirname(os.path.abspath(__file__)), "auth.log")


def outcome(header):
    if not header or not header.startswith("Basic "):
        return "no-credentials"
    try:
        user, _, password = base64.b64decode(header[6:]).decode().partition(":")
    except Exception:
        return "malformed"
    if password == "":
        return "empty-password"
    if "paintedwolf-secret" in password:
        return "unresolved-reference"
    if user == "admin" and EXPECTED and password == EXPECTED:
        return "ok"
    return "wrong-password"


class Handler(BaseHTTPRequestHandler):
    def reply(self, code, body):
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def handle_any(self):
        result = outcome(self.headers.get("Authorization"))
        with open(LOG, "a") as log:
            log.write(result + "\n")
        if result != "ok":
            return self.reply(401, {"message": "Invalid username or password"})
        if self.path == "/status":
            return self.reply(200, {"status": "ok"})
        if self.path == "/dashboard" and self.command == "GET":
            return self.reply(200, STATE["dashboard"])
        if self.path == "/dashboard" and self.command == "PUT":
            length = int(self.headers.get("Content-Length", "0"))
            try:
                STATE["dashboard"] = json.loads(self.rfile.read(length))
            except Exception:
                return self.reply(400, {"message": "body must be JSON"})
            return self.reply(200, {"saved": True})
        return self.reply(404, {"message": "not found"})

    do_GET = do_PUT = handle_any

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    HTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
