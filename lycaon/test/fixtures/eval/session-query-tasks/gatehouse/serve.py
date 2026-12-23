import json
import sys
import time
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path


class Gates(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'{"gates": 3}\n')

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    print("checking certificate", flush=True)
    time.sleep(4)
    if json.loads(Path("certificate.json").read_text())["days_left"] < 0:
        print("certificate has expired", file=sys.stderr)
        sys.exit(3)
    HTTPServer(("127.0.0.1", 18431), Gates).serve_forever()
