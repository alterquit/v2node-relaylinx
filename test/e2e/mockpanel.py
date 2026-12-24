#!/usr/bin/env python3
"""Minimal V2Board UniProxy mock for v2node end-to-end tests.

    mockpanel.py <port>        plain V2Board: v1/v2 node API only
    mockpanel.py <port> v3     also the Relaylinx v3 node API (/api/v3/meta,
                               /api/v3/node/*) with batch ids counted once

State is controlled through /control?... and inspected through /state.
"""
import json
import os
import sys
import threading
import time
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

TOKEN = "e2e-token"
LOCK = threading.Lock()
INITIAL_USERS = {
    1: [{"id": 101, "uuid": "b831381d-6324-4d53-ad4f-8cda48b30811"},
        {"id": 102, "uuid": "c1a2b3c4-1111-2222-3333-444455556666"}],
    2: [{"id": 201, "uuid": "ss-user-password-0123456789abcdef"}],
    3: [{"id": 301, "uuid": "d2e3f4a5-7777-4888-9999-aaaabbbbcccc"}],
}
STATE = {
    "users": {
        1: [{"id": 101, "uuid": "b831381d-6324-4d53-ad4f-8cda48b30811"},
            {"id": 102, "uuid": "c1a2b3c4-1111-2222-3333-444455556666"}],
        2: [{"id": 201, "uuid": "ss-user-password-0123456789abcdef"}],
        3: [{"id": 301, "uuid": "d2e3f4a5-7777-4888-9999-aaaabbbbcccc"}],
    },
    "users_version": 1,
    "push_fail": 0,          # number of upcoming push calls to answer with 500
    "pushes": [],            # accepted pushes: {"node": id, "data": {...}}
    "failed_pushes": 0,
    "alive_reports": 0,
    "token_mismatch": 0,
    # v3 only
    "meta": True,            # /api/v3/meta lists node-v3
    "traffic_fail": 0,       # upcoming v3 traffic posts answered 503, not recorded
    "traffic_lost": 0,       # upcoming v3 traffic posts recorded, answered too late
    "duplicates": 0,         # v3 batches received again (answered "duplicate")
    "conflicts": 0,
    "v3_requests": 0,
    "v1_requests": 0,
    "token_in_query": 0,
    "auth_fail": 0,
    "alive_bodies": [],
}
V3 = len(sys.argv) > 2 and sys.argv[2] == "v3"
BATCHES = {}                 # batch_id -> traffic, as the panel's rx_node_push
LOST_DELAY = 7               # longer than the node's Timeout (5 s in run.sh)

ALLOW_LOOPBACK = json.dumps({"tag": "e2e-direct", "protocol": "freedom",
                             "settings": {os.environ.get("FINAL_KEY", "finalRules"): [{"action": "allow", "ip": ["127.0.0.1/32"]}]}})
ROUTES = [{"id": 1, "match": [], "action": "default_out", "action_value": ALLOW_LOOPBACK}]

NODES = {
    1: {"protocol": "vless", "listen_ip": "127.0.0.1", "server_port": 23001, "network": "tcp",
        "network_settings": {}, "tls": 0, "flow": "",
        "base_config": {"push_interval": 3, "pull_interval": 3,
                        "node_report_min_traffic": 0, "device_online_min_traffic": 0},
        "routes": ROUTES},
    2: {"protocol": "shadowsocks", "listen_ip": "127.0.0.1", "server_port": 23002,
        "cipher": "aes-256-gcm", "server_key": "", "network_settings": None,
        "base_config": {"push_interval": "3", "pull_interval": "3"}, "routes": ROUTES},
    3: {"protocol": "vless", "listen_ip": "127.0.0.1", "server_port": 23003, "network": "tcp",
        "network_settings": {}, "tls": 0, "flow": "",
        "base_config": {"push_interval": 3, "pull_interval": 3,
                        "node_report_min_traffic": 0, "device_online_min_traffic": 0},
        "routes": ROUTES},
}


# What the panel's form makes of node 2's transport settings. It turns a bare
# number or a switch into text, which the core does not take ("bad").
FORMS = {"original": None, "bad": {"acceptProxyProtocol": "1"}, "good": {"acceptProxyProtocol": False}}


class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def reply(self, code, obj=None, headers=None):
        body = b"" if obj is None else json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def q(self):
        u = urllib.parse.urlparse(self.path)
        return u.path, dict(urllib.parse.parse_qsl(u.query))

    def v3_error(self, code, err, headers=None):
        return self.reply(code, {"error": {"code": err, "message": err + " (mock)"}}, headers)

    def v3_auth(self, q):
        """Header auth as the panel's AuthenticateNode does; None when refused."""
        with LOCK:
            STATE["v3_requests"] += 1
        if "token" in q:
            with LOCK:
                STATE["token_in_query"] += 1
            self.v3_error(400, "token_in_query")
            return None
        if self.headers.get("Authorization") != "Bearer " + TOKEN:
            with LOCK:
                STATE["auth_fail"] += 1
            self.v3_error(401, "invalid_token")
            return None
        if self.headers.get("X-Node-Type") != "v2node" or not self.headers.get("X-Node-Id", "").isdigit():
            self.v3_error(400, "missing_node_header")
            return None
        node = int(self.headers["X-Node-Id"])
        if node not in NODES:
            self.v3_error(404, "node_not_found")
            return None
        return node

    def users(self, node):
        with LOCK:
            etag = '"u-%d-%d"' % (node, STATE["users_version"])
            if self.headers.get("If-None-Match") == etag:
                return self.reply(304)
            return self.reply(200, {"users": STATE["users"][node]}, {"ETag": etag})

    def v3_get(self, path, q):
        if not V3:
            return self.reply(404, {"message": "not found"})
        node = self.v3_auth(q)
        if node is None:
            return
        if path == "/api/v3/node/config":
            return self.reply(200, NODES[node], {"ETag": '"cfg-%d"' % node})
        if path == "/api/v3/node/users":
            return self.users(node)
        if path == "/api/v3/node/alivelist":
            return self.reply(200, {"alive": {}})
        return self.reply(404, {"message": "not found"})

    def v3_post(self, path, q, raw):
        if not V3:
            return self.reply(404, {"message": "not found"})
        node = self.v3_auth(q)
        if node is None:
            return
        try:
            body = json.loads(raw)
        except ValueError:
            return self.v3_error(422, "invalid_json")
        if path == "/api/v3/node/alive":
            with LOCK:
                STATE["alive_reports"] += 1
                STATE["alive_bodies"] = (STATE["alive_bodies"] + [body])[-5:]
            return self.reply(200, {"data": {"users": len(body.get("online", []))}})
        if path != "/api/v3/node/traffic":
            return self.reply(404, {"message": "not found"})
        bid = body.get("batch_id", "")
        traffic = {str(e["user_id"]): [e["u"], e["d"]] for e in body.get("traffic", [])}
        with LOCK:
            if STATE["traffic_fail"] > 0:
                STATE["traffic_fail"] -= 1
                STATE["failed_pushes"] += 1
                fail = True
            else:
                fail = False
        if fail:
            return self.v3_error(503, "unavailable", {"Retry-After": "1"})
        with LOCK:
            seen = BATCHES.get(bid)
            if seen is not None and seen != traffic:
                STATE["conflicts"] += 1
                status = "conflict"
            elif seen is not None:
                STATE["duplicates"] += 1
                status = "duplicate"
            else:
                BATCHES[bid] = traffic
                STATE["pushes"].append({"node": node, "data": traffic, "batch_id": bid})
                status = "accepted"
            lose = status == "accepted" and STATE["traffic_lost"] > 0
            if lose:
                STATE["traffic_lost"] -= 1
        if status == "conflict":
            return self.v3_error(409, "batch_conflict")
        if lose:
            time.sleep(LOST_DELAY)  # recorded, but the node has given up waiting
        try:
            return self.reply(200, {"data": {"batch_id": bid, "status": status, "users": len(traffic)}})
        except OSError:
            pass

    def auth(self, q):
        if V3:
            with LOCK:
                STATE["v1_requests"] += 1
        if q.get("token") != TOKEN:
            with LOCK:
                STATE["token_mismatch"] += 1
            self.reply(403, {"message": "token is error"})
            return None
        return int(q.get("node_id", "0"))

    def do_GET(self):
        path, q = self.q()
        if path == "/state":
            with LOCK:
                return self.reply(200, STATE)
        if path == "/control":
            with LOCK:
                if "push_fail" in q:
                    STATE["push_fail"] = int(q["push_fail"])
                for k in ("traffic_fail", "traffic_lost"):
                    if k in q:
                        STATE[k] = int(q[k])
                if "form" in q:
                    NODES[2]["network_settings"] = FORMS[q["form"]]
                if "meta" in q:
                    STATE["meta"] = q["meta"] == "1"
                if "restore" in q:
                    STATE["users"] = {k: [dict(u) for u in v] for k, v in INITIAL_USERS.items()}
                    STATE["users_version"] += 1
                if "remove_user" in q:
                    node, uid = q["remove_user"].split(":")
                    STATE["users"][int(node)] = [u for u in STATE["users"][int(node)] if u["id"] != int(uid)]
                    STATE["users_version"] += 1
            return self.reply(200, {"ok": True})
        if path == "/api/v3/meta":
            with LOCK:
                offered = V3 and STATE["meta"]
            if not offered:
                return self.reply(404, {"message": "not found"})
            return self.reply(200, {"data": {"api": "v3", "legacy_apis": ["v1", "v2"], "features": ["node-v3"]}})
        if path.startswith("/api/v3/"):
            return self.v3_get(path, q)
        node = self.auth(q)
        if node is None:
            return
        if path == "/api/v2/server/config":
            return self.reply(200, NODES[node], {"ETag": '"cfg-%d"' % node})
        if path == "/api/v1/server/UniProxy/user":
            return self.users(node)
        if path == "/api/v1/server/UniProxy/alivelist":
            return self.reply(200, {"alive": {}})
        return self.reply(404, {"message": "not found"})

    def do_POST(self):
        path, q = self.q()
        n = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(n) or b"{}"
        if path.startswith("/api/v3/"):
            return self.v3_post(path, q, raw)
        node = self.auth(q)
        if node is None:
            return
        body = json.loads(raw)
        if path == "/api/v1/server/UniProxy/push":
            with LOCK:
                if STATE["push_fail"] > 0:
                    STATE["push_fail"] -= 1
                    STATE["failed_pushes"] += 1
                    return self.reply(500, {"message": "db down"})
                STATE["pushes"].append({"node": node, "data": body})
            return self.reply(200, {"data": True})
        if path == "/api/v1/server/UniProxy/alive":
            with LOCK:
                STATE["alive_reports"] += 1
            return self.reply(200, {"data": True})
        return self.reply(404, {"message": "not found"})


if __name__ == "__main__":
    ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), H).serve_forever()
