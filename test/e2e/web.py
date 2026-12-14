"""Browser checkout for the lab. Clients cannot choose Kubernetes paths or credentials."""

import argparse
import json
import threading
import time
from collections import deque
from concurrent.futures import ThreadPoolExecutor
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlsplit

import scenario as s

PAGE = Path(__file__).with_name("index.html")
ROUTES = {f"/orders/dev{n}/{region}": (n, region) for n in (1, 2) for region in s.sites}
snapshot = b'{"apps":{}}'


def releases(n):
    items = json.loads(
        s.kubectl(n, "get", "helmreleases", "-A", "-ojson", "--request-timeout=5s")
    )["items"]
    health = {}
    for item in items:
        meta = item["metadata"]
        if meta["name"] not in ("payments", "payments-check"):
            continue
        conditions = item.get("status", {}).get("conditions", [])
        ready = next((c for c in conditions if c["type"] == "Ready"), {})
        reason = (
            "Ready" if ready.get("status") == "True" else ready.get("reason", "Pending")
        )
        health.setdefault(meta["namespace"], {})[meta["name"]] = reason
    result = {}
    for site, releases in health.items():
        check = releases.get("payments-check", "Pending")
        result[site] = (
            check if check != "Ready" else releases.get("payments", "Pending")
        )
    return result


def policy():
    p = s.get(2, "ppol", s.target)
    status = p.get("status", {})
    return {
        "phase": status.get("phase", "Pending"),
        "mode": p["spec"]["mode"],
        "message": status.get("message", ""),
        "soak": p["spec"]["soak"],
        "healthySince": status.get("healthySince"),
        "timeout": p["spec"]["timeout"],
        "candidate": status.get("candidateDigest"),
        "pinned": status.get("currentDigest"),
    }


def result(task, fallback):
    try:
        return task.result()
    except (RuntimeError, ValueError, OSError, KeyError):
        return fallback


def monitor():
    global snapshot
    changes = deque(maxlen=32)
    versions = {}
    last = None
    with ThreadPoolExecutor(max_workers=7) as pool:
        while True:
            state = pool.submit(policy)
            helm = {n: pool.submit(releases, n) for n in (1, 2)}
            sites = {(n, r): pool.submit(s.payments, n, r) for n, r in ROUTES.values()}
            info = result(state, {"phase": "Unavailable", "mode": "Unknown"})
            now = int(time.time())
            if info["phase"] != last:
                changes.appendleft({"at": now, "phase": info["phase"]})
                last = info["phase"]
            apps = {}
            for (n, region), task in sites.items():
                name = f"dev{n}/{region}"
                serving = result(task, {})
                if (
                    serving.get("region") != region
                    or serving.get("environment") != f"dev{n}"
                ):
                    serving = {}
                serving["helm"] = result(helm[n], {}).get(region, "Unknown")
                apps[name] = serving
                version = serving.get("version")
                if version and versions.get(name) != version:
                    if name in versions:
                        changes.appendleft(
                            {
                                "at": now,
                                "name": name,
                                "before": versions[name],
                                "after": version,
                            }
                        )
                    versions[name] = version
            snapshot = json.dumps(
                {"at": now, "policy": info, "apps": apps, "changes": list(changes)}
            ).encode()
            time.sleep(3)


class Portal(BaseHTTPRequestHandler):
    def respond(self, body, status=200, mime="application/json"):
        self.send_response(status)
        self.send_header("Content-Type", mime + "; charset=utf-8")
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.send_header(
            "Content-Security-Policy",
            "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src 'self' data:; base-uri 'none'",
        )
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path = urlsplit(self.path).path
        if path == "/":
            self.respond(PAGE.read_bytes(), mime="text/html")
        elif path == "/state":
            self.respond(snapshot)
        else:
            self.respond(b"{}", 404)

    def do_POST(self):
        site = ROUTES.get(urlsplit(self.path).path)
        if not site or self.headers.get_content_type() != "application/json":
            return self.respond(b"{}", 400)
        try:
            length = int(self.headers.get("Content-Length", 0))
            if not 0 < length <= 512:
                raise ValueError
            data = json.loads(self.rfile.read(length))
            if not isinstance(data, dict) or set(data) != {"item", "count"}:
                raise ValueError
            if (
                type(data["count"]) is not int
                or not 1 <= data["count"] <= 9
                or not isinstance(data["item"], str)
            ):
                raise ValueError
        except (TypeError, ValueError):
            return self.respond(b"{}", 400)
        try:
            receipt = s.payments(*site, order=data)
            self.respond(json.dumps(receipt).encode(), 201)
        except (RuntimeError, ValueError, OSError):
            self.respond(b"{}", 503)

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=0)
    args = parser.parse_args()
    server = ThreadingHTTPServer((args.host, args.port), Portal)
    threading.Thread(target=monitor, daemon=True).start()
    print(f"Relay Coffee    http://{args.host}:{server.server_port}", flush=True)
    server.serve_forever()
