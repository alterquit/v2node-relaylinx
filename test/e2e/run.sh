#!/usr/bin/env bash
# End-to-end check of v2node against a mock V2Board panel and a real Xray client.
#
#   test/e2e/run.sh <path-to-v2node> <path-to-xray>
#
# Checks: traffic is reported exactly once even when the panel fails pushes,
# removed users are disconnected (VLESS and Shadowsocks), the last traffic is
# flushed on SIGTERM, and a broken config file does not take the node down.
set -u
V2NODE=$(realpath "$1"); XRAY=$(realpath "$2")
HERE=$(cd "$(dirname "$0")" && pwd)
W=$(mktemp -d); trap 'kill $(jobs -p) 2>/dev/null; pkill -P $$ 2>/dev/null; rm -rf "$W"' EXIT
export NO_PROXY= no_proxy=
pass=0; fail=0
check() { if eval "$2"; then echo "PASS  $1"; pass=$((pass+1)); else echo "FAIL  $1"; fail=$((fail+1)); fi; }
state() { curl -s http://127.0.0.1:18080/state | python3 -c "import json,sys;s=json.load(sys.stdin);t={}
[t.__setitem__(u,t.get(u,0)+v[1]) for p in s['pushes'] for u,v in p['data'].items()]
print(s['failed_pushes'], t.get('$1',0))"; }
fetch() { curl -s --socks5-hostname 127.0.0.1:$1 -o "$W/out" -w '%{size_download}' "http://127.0.0.1:18090/$2"; }

mkdir -p "$W/www"; head -c 20000000 /dev/urandom > "$W/www/big.bin"; head -c 300000 /dev/urandom > "$W/www/small.bin"
head -c 300000000 /dev/zero > "$W/www/huge.bin"
(cd "$W/www" && exec python3 -m http.server 18090 --bind 127.0.0.1 >/dev/null 2>&1) &
python3 "$HERE/mockpanel.py" 18080 >/dev/null 2>&1 &
cat > "$W/config.json" <<JSON
{"Log":{"Level":"info","Output":"","Access":"none"},
 "Nodes":[{"ApiHost":"http://127.0.0.1:18080","NodeID":1,"ApiKey":"e2e-token","Timeout":5},
          {"ApiHost":"http://127.0.0.1:18080","NodeID":2,"ApiKey":"e2e-token","Timeout":5}]}
JSON
chmod 600 "$W/config.json"
cat > "$W/client.json" <<JSON
{"log":{"loglevel":"warning"},
 "inbounds":[{"tag":"v","listen":"127.0.0.1","port":10808,"protocol":"socks"},{"tag":"s","listen":"127.0.0.1","port":10809,"protocol":"socks"}],
 "outbounds":[{"tag":"vless","protocol":"vless","settings":{"vnext":[{"address":"127.0.0.1","port":23001,"users":[{"id":"b831381d-6324-4d53-ad4f-8cda48b30811","encryption":"none"}]}]}},
              {"tag":"ss","protocol":"shadowsocks","settings":{"servers":[{"address":"127.0.0.1","port":23002,"method":"aes-256-gcm","password":"ss-user-password-0123456789abcdef"}]}}],
 "routing":{"rules":[{"type":"field","inboundTag":["v"],"outboundTag":"vless"},{"type":"field","inboundTag":["s"],"outboundTag":"ss"}]}}
JSON
sleep 1
"$V2NODE" server -c "$W/config.json" > "$W/v2node.log" 2>&1 & VP=$!
"$XRAY" run -c "$W/client.json" > "$W/xray.log" 2>&1 &
sleep 3

# 1. traffic survives panel failures and is reported once
curl -s "http://127.0.0.1:18080/control?push_fail=2" >/dev/null
check "VLESS download through v2node" '[ "$(fetch 10808 big.bin)" = 20000000 ] && cmp -s "$W/out" "$W/www/big.bin"'
check "Shadowsocks download through v2node" '[ "$(fetch 10809 small.bin)" = 300000 ]'
sleep 13
read failed down101 <<<"$(state 101)"; read _ down201 <<<"$(state 201)"
check "panel failures happened ($failed)" '[ "$failed" -ge 1 ]'
check "VLESS traffic reported once after failures ($down101 bytes)" '[ "$down101" -ge 20000000 ] && [ "$down101" -lt 20100000 ]'
check "SS traffic reported once ($down201 bytes)" '[ "$down201" -ge 300000 ] && [ "$down201" -lt 400000 ]'

# 2. broken config file keeps the node running
cp "$W/config.json" "$W/config.good"; echo '{broken' > "$W/c.tmp"; mv "$W/c.tmp" "$W/config.json"; sleep 6
check "node survives a broken config" 'kill -0 $VP && [ "$(fetch 10808 small.bin)" = 300000 ]'
cp "$W/config.good" "$W/c.tmp"; mv "$W/c.tmp" "$W/config.json"; sleep 8
check "node reloads a fixed config" 'grep -q "重启成功" "$W/v2node.log" && [ "$(fetch 10808 small.bin)" = 300000 ]'

# 3. removed users are disconnected
for p in 10808 10809; do (curl -s --socks5-hostname 127.0.0.1:$p --limit-rate 2M -o /dev/null -w '%{size_download}' http://127.0.0.1:18090/huge.bin > "$W/slow-$p"; echo " $?" >> "$W/slow-$p") & done
sleep 2; curl -s "http://127.0.0.1:18080/control?remove_user=1:101" >/dev/null; curl -s "http://127.0.0.1:18080/control?remove_user=2:201" >/dev/null
sleep 25   # node 2 has no user left: the node waits for the third empty list
check "removed VLESS user's download was cut" '[ -s "$W/slow-10808" ] && ! grep -q "^300000000 " "$W/slow-10808"'
check "removed SS user's download was cut" '[ -s "$W/slow-10809" ] && ! grep -q "^300000000 " "$W/slow-10809"'

# 4. SIGTERM flushes the last traffic
curl -s "http://127.0.0.1:18080/control?restore=1" >/dev/null; sleep 7   # users re-added on next pull
read _ before <<<"$(state 201)"
echo "      flush probe download: $(fetch 10809 small.bin) bytes"
kill -TERM $VP; for i in $(seq 1 100); do kill -0 $VP 2>/dev/null || break; sleep 0.2; done
read _ after <<<"$(state 201)"
check "v2node exits on SIGTERM" '! kill -0 $VP 2>/dev/null'
check "node token never appears in the log" '! grep -q "e2e-token" "$W/v2node.log"'
check "traffic since the last push is flushed on exit ($((after-before)) bytes)" '[ $((after-before)) -ge 300000 ]'

# 5. audit records (the mock asks for connections and refuses the first report)
curl -s http://127.0.0.1:18080/state > "$W/state.json"
audit() { python3 - "$W/state.json" "$1" <<'PY'
import json, sys
s = json.load(open(sys.argv[1])); reports = s["audit"]
events = [(r["node"], e["code"], (e.get("detail") or {}).get("how")) for r in reports for e in r["data"]["events"]]
used = {}
for r in reports:
    for c in r["data"]["connections"]:
        u = used.setdefault(c["user_id"], [0, 0, 0]); u[0] += c["conns"]; u[1] += c["u"]; u[2] += c["d"]
pushed = {}
for p in s["pushes"]:
    for uid, v in p["data"].items():
        u = pushed.setdefault(int(uid), [0, 0]); u[0] += v[0]; u[1] += v[1]
text = json.dumps(reports)
ok = {
    "events": all((n, "node_started", "start") in events and (n, "node_started", "reload") in events and (n, "node_stopped", None) in events for n in (1, 2)),
    "traffic": bool(pushed) and all(used.get(uid, [0, 0, 0])[1:] == v for uid, v in pushed.items()),
    "conns": used.get(101, [0])[0] >= 3 and used.get(201, [0])[0] >= 3,
    "private": s["audit_bad"] == 0 and not any(x in text for x in ("127.0.0.1", "18090", "huge.bin", "b831381d", "ss-user-password", "e2e-token")),
}[sys.argv[2]]
if not ok: print(sys.argv[2], events, used, pushed)
sys.exit(0 if ok else 1)
PY
}
check "audit: start, reload and stop of both nodes" 'audit events'
check "audit: the bytes per customer are those of the traffic reports" 'audit traffic'
check "audit: connections are counted" 'audit conns'
check "audit: no address, destination, UUID or token in a report" 'audit private'
echo; echo "$pass passed, $fail failed"
if [ $fail -ne 0 ]; then echo "--- v2node log (tail) ---"; tail -n 40 "$W/v2node.log"; fi
[ $fail -eq 0 ]
