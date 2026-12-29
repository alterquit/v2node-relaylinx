#!/usr/bin/env python3
"""Minimal V2Board UniProxy mock for v2node end-to-end tests.

State is controlled through /control?... and inspected through /state.
"""
import json
import os
import sys
import threading
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

TOKEN = "e2e-token"
LOCK = threading.Lock()
INITIAL_USERS = {
    1: [{"id": 101, "uuid": "b831381d-6324-4d53-ad4f-8cda48b30811"},
        {"id": 102, "uuid": "c1a2b3c4-1111-2222-3333-444455556666"}],
    2: [{"id": 201, "uuid": "ss-user-password-0123456789abcdef"}],
}
STATE = {
    "users": {
        1: [{"id": 101, "uuid": "b831381d-6324-4d53-ad4f-8cda48b30811"},
            {"id": 102, "uuid": "c1a2b3c4-1111-2222-3333-444455556666"}],
        2: [{"id": 201, "uuid": "ss-user-password-0123456789abcdef"}],
    },
    "users_version": 1,
    "push_fail": 0,          # number of upcoming push calls to answer with 500
    "pushes": [],            # accepted pushes: {"node": id, "data": {...}}
    "failed_pushes": 0,
    "alive_reports": 0,
    "token_mismatch": 0,
    "audit_fail": 1,         # number of upcoming audit reports to answer with 503
    "audit": [],             # accepted audit reports: {"node": id, "data": {...}}
    "audit_bad": 0,          # audit calls with the token in the URL or a wrong header
    "update": None,          # what script/updater.sh hears next, once: {"version", "job"}
    "updates": [],           # what it said
}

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
}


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

    def auth(self, q):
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
                if "version" in q:
                    STATE["update"] = {"version": q["version"], "job": q["job"]}
                if "restore" in q:
                    STATE["users"] = {k: [dict(u) for u in v] for k, v in INITIAL_USERS.items()}
                    STATE["users_version"] += 1
                if "remove_user" in q:
                    node, uid = q["remove_user"].split(":")
                    STATE["users"][int(node)] = [u for u in STATE["users"][int(node)] if u["id"] != int(uid)]
                    STATE["users_version"] += 1
            return self.reply(200, {"ok": True})
        if path == "/api/v3/meta":
            return self.reply(200, {"data": {"features": ["node-audit"], "node_audit": {"connections": True}}})
        node = self.auth(q)
        if node is None:
            return
        if path == "/api/v2/server/config":
            return self.reply(200, NODES[node], {"ETag": '"cfg-%d"' % node})
        if path == "/api/v1/server/UniProxy/user":
            with LOCK:
                etag = '"u-%d-%d"' % (node, STATE["users_version"])
                if self.headers.get("If-None-Match") == etag:
                    return self.reply(304)
                return self.reply(200, {"users": STATE["users"][node]}, {"ETag": etag})
        if path == "/api/v1/server/UniProxy/alivelist":
            return self.reply(200, {"alive": {}})
        return self.reply(404, {"message": "not found"})

    def do_POST(self):
        path, q = self.q()
        if path == "/api/v3/node/audit":
            data = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))))
            with LOCK:
                if q or self.headers.get("Authorization") != "Bearer " + TOKEN:
                    STATE["audit_bad"] += 1
                    return self.reply(401, {})
                if STATE["audit_fail"] > 0:
                    STATE["audit_fail"] -= 1
                    return self.reply(503, {})
                STATE["audit"].append({"node": int(self.headers["X-Node-Id"]), "data": data})
            return self.reply(200, {"data": {"report_id": data["report_id"]}})
        if path == "/api/v3/node/update":
            data = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))))
            if q or self.headers.get("Authorization") != "Bearer " + TOKEN:
                return self.reply(401, {})
            with LOCK:
                STATE["updates"].append(data)
                answer, STATE["update"] = STATE["update"], None
            return self.reply(200, {"data": answer or {}})
        node = self.auth(q)
        if node is None:
            return
        n = int(self.headers.get("Content-Length", "0"))
        body = json.loads(self.rfile.read(n) or b"{}")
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
