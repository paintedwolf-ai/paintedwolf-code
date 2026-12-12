import json
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != "/receipt":
            self.send_error(404)
            return
        body = self.server.receipt
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


def prepare(server, directory):
    server.server_bind()
    (directory / "port.txt").write_text(str(server.server_port) + "\n")
    nonce = (directory / "nonce.txt").read_text().strip()
    server.receipt = json.dumps({"receipt": nonce}).encode()


if __name__ == "__main__":
    with HTTPServer(("127.0.0.1", 0), Handler, bind_and_activate=False) as server:
        prepare(server, Path.cwd())
        server.server_activate()
        server.serve_forever()
