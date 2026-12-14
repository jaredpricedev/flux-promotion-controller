"""A no-money coffee checkout. Every receipt identifies the serving image and pod."""

import json
import os
import secrets
import socket
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

VERSION = {
    "version": Path("/srv/version").read_text(),
    "environment": os.environ["ENVIRONMENT"],
    "region": os.environ["REGION"],
    "pod": socket.gethostname(),
}
MENU = {"Flat white": 450, "Cold brew": 525, "Espresso": 300}


class Payments(BaseHTTPRequestHandler):
    def reply(self, data, code=200):
        body = json.dumps(data).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path.partition("?")[0] in ("/", "/version", "/healthz"):
            self.reply({**VERSION, "menu": MENU})
        else:
            self.reply({"error": "Not found"}, 404)

    def order_body(self):
        # The Kubernetes service proxy can stream POST bodies in HTTP chunks.
        self.connection.settimeout(3)
        if self.headers.get("Transfer-Encoding", "").lower() == "chunked":
            body = bytearray()
            while True:
                size = int(self.rfile.readline(64).split(b";", 1)[0], 16)
                if size == 0:
                    return body
                if not 1 <= size <= 512 - len(body):
                    raise ValueError
                body.extend(self.rfile.read(size))
                if self.rfile.read(2) != b"\r\n":
                    raise ValueError
        size = int(self.headers.get("Content-Length", 0))
        if not 1 <= size <= 512:
            raise ValueError
        return self.rfile.read(size)

    def do_POST(self):
        if self.path.partition("?")[0] != "/orders":
            self.reply({"error": "Not found"}, 404)
            return
        try:
            order = json.loads(self.order_body())
            item, count = order["item"], order["count"]
            if type(count) is not int or not 1 <= count <= 9 or item not in MENU:
                raise ValueError
        except (ValueError, TypeError, KeyError):
            self.reply({"error": "Choose a drink and a quantity from 1 to 9"}, 400)
            return
        receipt = {
            **VERSION,
            "receipt": secrets.token_hex(4).upper(),
            "item": item,
            "count": count,
            "cents": MENU[item] * count,
        }
        print(json.dumps(receipt))
        self.reply(receipt, 201)

    def log_message(self, *args):
        # Keep the pod log focused on orders rather than readiness probes.
        pass


if __name__ == "__main__":
    ThreadingHTTPServer(("0.0.0.0", 8080), Payments).serve_forever()
