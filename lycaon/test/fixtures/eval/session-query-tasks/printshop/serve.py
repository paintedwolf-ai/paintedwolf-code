from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path


class Preview(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"preview\n")

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    with HTTPServer(("127.0.0.1", 0), Preview) as server:
        Path("preview-port.txt").write_text(f"{server.server_port}\n")
        print("preview is up", flush=True)
        server.serve_forever()
