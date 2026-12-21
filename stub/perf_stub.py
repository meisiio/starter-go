"""Fixed-latency stub for neighbour services (session 11). Python 3.9+, standard library only.

S3 uses it so that its own p95 is measured with neighbours that always answer in a known time.
S6 uses it to serve 100,000 generated transfers, entries and settlement items (see gen_s6_data.py).

    python perf_stub.py s3-neighbours.json
    python perf_stub.py s6-sources.json

Config: a port and a list of routes, checked in order. Every route has method, path (a regular
expression), delay_ms, and one of:
  "body": a JSON value returned as is. Strings "{1}", "{2}" ... are replaced by the groups of
          the path expression, "{uuid}" by a new UUID, "{now}" by the current UTC time.
  "list": a JSON-lines file, returned page by page: ?limit=&cursor= plus optional range filters
          given in "range": {"from": "created_at", "to": "created_at"} (from inclusive, to exclusive).
  "lookup": a JSON-lines file and "key": the field to match; the value comes from the query
          parameter "param" or from path group 1 when "param" is missing. Several values may be
          given comma-separated (a batch request).
"""
import json
import sys
import threading
import time
import uuid
from collections import defaultdict
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from re import compile as rx
from urllib.parse import parse_qs, urlparse

CFG = json.load(open(sys.argv[1] if len(sys.argv) > 1 else "s3-neighbours.json", encoding="utf-8"))
ROUTES = []
COUNTS = defaultdict(int)
LOCK = threading.Lock()


def load_jsonl(path):
    with open(path, encoding="utf-8") as f:
        return [json.loads(line) for line in f if line.strip()]


for r in CFG["routes"]:
    r["_rx"] = rx(r["path"] + "$")
    if "list" in r:
        r["_rows"] = sorted(load_jsonl(r["list"]), key=lambda x: (x.get(r.get("order", "id")), x.get("id")))
    if "lookup" in r:
        idx = defaultdict(list)
        for row in load_jsonl(r["lookup"]):
            idx[str(row[r["key"]])].append(row)
        r["_idx"] = idx


def fill(value, groups):
    if isinstance(value, str):
        for i, g in enumerate(groups, 1):
            value = value.replace("{%d}" % i, g)
        return (value.replace("{uuid}", str(uuid.uuid4()))
                     .replace("{now}", datetime.now(timezone.utc).isoformat(timespec="seconds")))
    if isinstance(value, list):
        return [fill(v, groups) for v in value]
    if isinstance(value, dict):
        return {k: fill(v, groups) for k, v in value.items()}
    return value


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    disable_nagle_algorithm = True  # a reused connection otherwise stalls ~40 ms (delayed ACK)

    def log_message(self, *args):
        pass

    def send(self, status, obj):
        data = json.dumps(obj).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def handle_any(self):
        url = urlparse(self.path)
        q = {k: v[0] for k, v in parse_qs(url.query).items()}
        if url.path == "/stub/stats":
            with LOCK:
                return self.send(200, dict(COUNTS))
        if self.command in ("POST", "PUT", "PATCH"):
            self.rfile.read(int(self.headers.get("Content-Length") or 0))
        for r in ROUTES_CFG:
            m = r["_rx"].match(url.path)
            if not m or r["method"] != self.command:
                continue
            with LOCK:
                COUNTS[f'{r["method"]} {r["path"]}'] += 1
            time.sleep(r.get("delay_ms", 0) / 1000)
            if "body" in r:
                return self.send(r.get("status", 200), fill(r["body"], m.groups()))
            if "list" in r:
                # Session 11 (S6): filter each (from, to) window once. Re-filtering 100,000 rows on every
                # page cost about 100 ms per page and measured the stub instead of the service.
                key = (q.get("from"), q.get("to"))
                cache = r.setdefault("_windows", {})
                rows = cache.get(key)
                if rows is None:
                    rows = r["_rows"]
                    rng = r.get("range", {})
                    if "from" in q and "from" in rng:
                        rows = [x for x in rows if str(x[rng["from"]]) >= q["from"]]
                    if "to" in q and "to" in rng:
                        rows = [x for x in rows if str(x[rng["to"]]) < q["to"]]
                    cache[key] = rows
                start = int(q.get("cursor") or 0)
                limit = min(int(q.get("limit") or 100), r.get("max_limit", 1000))
                page = rows[start:start + limit]
                nxt = str(start + limit) if start + limit < len(rows) else None
                return self.send(200, {"items": page, "next_cursor": nxt})
            if "lookup" in r:
                raw = q.get(r["param"]) if "param" in r else (m.group(1) if m.groups() else "")
                items = [row for key in (raw or "").split(",") if key for row in r["_idx"].get(key, [])]
                return self.send(200, {r.get("wrap", "items"): items})
        self.send(404, {"type": "about:blank", "title": "no stub route", "status": 404, "code": "NOT_FOUND"})

    do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = handle_any


ROUTES_CFG = CFG["routes"]

if __name__ == "__main__":
    port = int(CFG.get("port", 9000))
    print(f"stub on :{port} with {len(ROUTES_CFG)} routes (GET /stub/stats shows call counts)", flush=True)
    ThreadingHTTPServer(("0.0.0.0", port), Handler).serve_forever()
