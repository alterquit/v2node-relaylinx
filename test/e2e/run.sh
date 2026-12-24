#!/usr/bin/env bash
# End-to-end check of v2node against a mock V2Board panel and a real Xray client.
#
#   test/e2e/run.sh <path-to-v2node> <path-to-xray>
#
# Checks: traffic is reported exactly once even when the panel fails pushes,
# removed users are disconnected (VLESS and Shadowsocks), the last traffic is
# flushed on SIGTERM, a broken config file does not take the node down, and
# neither does a value in the panel that the core cannot take: the node keeps
# its last working config, the others are not touched, and a connection that
# stays open across the reload that follows is counted to the last byte.
# A second mock panel offers the v3 node API (node 3): v2node must find it
# through /api/v3/meta, send the token only in the Authorization header,
# resend a batch whose answer was lost with the same batch id (counted once),
# and keep unconfirmed batches on disk across a restart.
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
# v3 panel: duplicates, failed posts, bytes down for user 301, v3 requests,
# v1 requests, refused requests (token in query, bad auth, batch conflicts)
state3() { curl -s http://127.0.0.1:18081/state | python3 -c "import json,sys;s=json.load(sys.stdin)
print(s['duplicates'], s['failed_pushes'], sum(p['data'].get('301',[0,0])[1] for p in s['pushes']), s['v3_requests'], s['v1_requests'], s['token_in_query']+s['auth_fail']+s['conflicts'])"; }
alive3() { curl -s http://127.0.0.1:18081/state | python3 -c "import json,sys;b=json.load(sys.stdin)['alive_bodies']
print('ok' if b and isinstance(b[-1].get('online'),list) and b[-1]['online'] and b[-1]['online'][0].get('user_id')==301 and isinstance(b[-1]['online'][0].get('ips'),list) else 'bad')"; }
SPOOL3="$W/spool/127.0.0.1_18081-3/pending"

mkdir -p "$W/www"; head -c 20000000 /dev/urandom > "$W/www/big.bin"; head -c 300000 /dev/urandom > "$W/www/small.bin"
head -c 300000000 /dev/zero > "$W/www/huge.bin"
(cd "$W/www" && exec python3 -m http.server 18090 --bind 127.0.0.1 >/dev/null 2>&1) &
python3 "$HERE/mockpanel.py" 18080 >/dev/null 2>&1 &
python3 "$HERE/mockpanel.py" 18081 v3 >/dev/null 2>&1 &
cat > "$W/config.json" <<JSON
{"Log":{"Level":"info","Output":"","Access":"none"},
 "Nodes":[{"ApiHost":"http://127.0.0.1:18080","NodeID":1,"ApiKey":"e2e-token","Timeout":5},
          {"ApiHost":"http://127.0.0.1:18080","NodeID":2,"ApiKey":"e2e-token","Timeout":5},
          {"ApiHost":"http://127.0.0.1:18081","NodeID":3,"ApiKey":"e2e-token","Timeout":5}]}
JSON
chmod 600 "$W/config.json"
cat > "$W/client.json" <<JSON
{"log":{"loglevel":"warning"},
 "inbounds":[{"tag":"v","listen":"127.0.0.1","port":10808,"protocol":"socks"},{"tag":"s","listen":"127.0.0.1","port":10809,"protocol":"socks"},
             {"tag":"w","listen":"127.0.0.1","port":10810,"protocol":"socks"}],
 "outbounds":[{"tag":"vless","protocol":"vless","settings":{"vnext":[{"address":"127.0.0.1","port":23001,"users":[{"id":"b831381d-6324-4d53-ad4f-8cda48b30811","encryption":"none"}]}]}},
              {"tag":"ss","protocol":"shadowsocks","settings":{"servers":[{"address":"127.0.0.1","port":23002,"method":"aes-256-gcm","password":"ss-user-password-0123456789abcdef"}]}},
              {"tag":"vless3","protocol":"vless","settings":{"vnext":[{"address":"127.0.0.1","port":23003,"users":[{"id":"d2e3f4a5-7777-4888-9999-aaaabbbbcccc","encryption":"none"}]}]}}],
 "routing":{"rules":[{"type":"field","inboundTag":["v"],"outboundTag":"vless"},{"type":"field","inboundTag":["s"],"outboundTag":"ss"},
                     {"type":"field","inboundTag":["w"],"outboundTag":"vless3"}]}}
JSON
sleep 1
"$V2NODE" server -c "$W/config.json" > "$W/v2node.log" 2>&1 & VP=$!
"$XRAY" run -c "$W/client.json" > "$W/xray.log" 2>&1 &
sleep 3

# 1. traffic survives panel failures and is reported once
curl -s "http://127.0.0.1:18080/control?push_fail=2" >/dev/null
# v3: one post answered 503, then one recorded whose answer comes too late
curl -s "http://127.0.0.1:18081/control?traffic_fail=1&traffic_lost=1" >/dev/null
check "VLESS download through v2node" '[ "$(fetch 10808 big.bin)" = 20000000 ] && cmp -s "$W/out" "$W/www/big.bin"'
check "Shadowsocks download through v2node" '[ "$(fetch 10809 small.bin)" = 300000 ]'
check "VLESS download through the v3 node" '[ "$(fetch 10810 big.bin)" = 20000000 ]'
sleep 13
read failed down101 <<<"$(state 101)"; read _ down201 <<<"$(state 201)"
check "panel failures happened ($failed)" '[ "$failed" -ge 1 ]'
check "VLESS traffic reported once after failures ($down101 bytes)" '[ "$down101" -ge 20000000 ] && [ "$down101" -lt 20100000 ]'
check "SS traffic reported once ($down201 bytes)" '[ "$down201" -ge 300000 ] && [ "$down201" -lt 400000 ]'
for i in $(seq 1 40); do
  read dups failed3 down301 v3req v1req refused <<<"$(state3)"
  [ "$dups" -ge 1 ] && [ "$down301" -ge 20000000 ] && break; sleep 1
done
check "v3 node found the v3 API and used only it ($v3req v3, $v1req v1, $refused refused)" '[ "$v3req" -gt 0 ] && [ "$v1req" = 0 ] && [ "$refused" = 0 ]'
check "v3 panel failure happened ($failed3)" '[ "$failed3" -ge 1 ]'
check "v3 batch with a lost answer resent with the same id ($dups duplicates)" '[ "$dups" -ge 1 ]'
check "v3 traffic counted exactly once ($down301 bytes)" '[ "$down301" -ge 20000000 ] && [ "$down301" -lt 20100000 ]'
check "v3 online report uses the v3 body" '[ "$(alive3)" = ok ]'
check "v3 spool empty once the panel confirmed everything" '[ -z "$(ls -A "$SPOOL3" 2>/dev/null)" ]'

# 2. broken config file keeps the node running
cp "$W/config.json" "$W/config.good"; echo '{broken' > "$W/c.tmp"; mv "$W/c.tmp" "$W/config.json"; sleep 6
check "node survives a broken config" 'kill -0 $VP && [ "$(fetch 10808 small.bin)" = 300000 ]'
cp "$W/config.good" "$W/c.tmp"; mv "$W/c.tmp" "$W/config.json"; sleep 8
check "node reloads a fixed config" 'grep -q "重启成功" "$W/v2node.log" && [ "$(fetch 10808 small.bin)" = 300000 ]'

# 2b. a bad value in the panel's form of one node (node 2)
refused() { grep -c "cannot be used" "$W/v2node.log"; }
reloads() { grep -c "重启成功" "$W/v2node.log"; }
sleep 4; read _ before101 <<<"$(state 101)"; before=$(reloads)
(curl -s --socks5-hostname 127.0.0.1:10808 --limit-rate 1M -o /dev/null -w '%{size_download}' http://127.0.0.1:18090/big.bin > "$W/across") & AC=$!
sleep 1; curl -s "http://127.0.0.1:18080/control?form=bad" >/dev/null; sleep 9
check "v2node survives a bad value in the panel" 'kill -0 $VP'
check "the reason is logged once" '[ "$(refused)" = 1 ]'
check "nothing was reloaded" '[ "$(reloads)" = "$before" ]'
check "the node with the bad value serves with its last config" '[ "$(fetch 10809 small.bin)" = 300000 ]'
curl -s "http://127.0.0.1:18080/control?form=good" >/dev/null; sleep 5
check "the corrected value is taken over" '[ "$(reloads)" = $((before+1)) ] && [ "$(fetch 10809 small.bin)" = 300000 ]'
wait $AC; sleep 5; read _ after101 <<<"$(state 101)"
check "a download on the other node went on throughout ($(cat "$W/across") bytes)" '[ "$(cat "$W/across")" = 20000000 ]'
check "and was counted in full ($((after101-before101)) bytes)" '[ $((after101-before101)) -ge 20000000 ] && [ $((after101-before101)) -lt 20100000 ]'

# 3. removed users are disconnected
for p in 10808 10809; do (curl -s --socks5-hostname 127.0.0.1:$p --limit-rate 2M -o /dev/null -w '%{size_download}' http://127.0.0.1:18090/huge.bin > "$W/slow-$p"; echo " $?" >> "$W/slow-$p") & done
sleep 2; curl -s "http://127.0.0.1:18080/control?remove_user=1:101" >/dev/null; curl -s "http://127.0.0.1:18080/control?remove_user=2:201" >/dev/null
sleep 12
check "removed VLESS user's download was cut" '[ -s "$W/slow-10808" ] && ! grep -q "^300000000 " "$W/slow-10808"'
check "removed SS user's download was cut" '[ -s "$W/slow-10809" ] && ! grep -q "^300000000 " "$W/slow-10809"'

# 4. SIGTERM flushes the last traffic
curl -s "http://127.0.0.1:18080/control?restore=1" >/dev/null; sleep 7   # users re-added on next pull
read _ before <<<"$(state 201)"
read _ _ before301 _ _ _ <<<"$(state3)"
curl -s "http://127.0.0.1:18081/control?traffic_fail=100000" >/dev/null   # v3 panel refuses all traffic
echo "      flush probe download: $(fetch 10809 small.bin) bytes, v3: $(fetch 10810 small.bin) bytes"
kill -TERM $VP; for i in $(seq 1 100); do kill -0 $VP 2>/dev/null || break; sleep 0.2; done
read _ after <<<"$(state 201)"
check "v2node exits on SIGTERM" '! kill -0 $VP 2>/dev/null'
check "node token never appears in the log" '! grep -q "e2e-token" "$W/v2node.log"'
check "traffic since the last push is flushed on exit ($((after-before)) bytes)" '[ $((after-before)) -ge 300000 ]'
check "unconfirmed v3 traffic is on disk after exit ($(ls "$SPOOL3" 2>/dev/null | wc -l) batches)" '[ -n "$(ls -A "$SPOOL3" 2>/dev/null)" ]'

# 5. the next start sends the batches left on disk, and a bad value in one
# node's form does not keep the others from starting
curl -s "http://127.0.0.1:18081/control?traffic_fail=0" >/dev/null
curl -s "http://127.0.0.1:18080/control?form=bad" >/dev/null
"$V2NODE" server -c "$W/config.json" >> "$W/v2node.log" 2>&1 & VP=$!
for i in $(seq 1 40); do
  read _ _ after301 _ _ _ <<<"$(state3)"
  [ $((after301-before301)) -ge 300000 ] && [ -z "$(ls -A "$SPOOL3" 2>/dev/null)" ] && break; sleep 0.5
done
check "v3 batches left on disk are sent after a restart ($((after301-before301)) bytes)" '[ $((after301-before301)) -ge 300000 ] && [ $((after301-before301)) -lt 400000 ]'
check "v3 spool empty after the resend" '[ -z "$(ls -A "$SPOOL3" 2>/dev/null)" ]'
check "the good nodes start without the bad one" '[ "$(fetch 10808 small.bin)" = 300000 ] && [ "$(fetch 10809 small.bin)" != 300000 ]'
curl -s "http://127.0.0.1:18080/control?form=original" >/dev/null
for i in $(seq 1 70); do [ "$(fetch 10809 small.bin)" = 300000 ] && break; sleep 1; done
check "the left-out node starts by itself once corrected" '[ "$(fetch 10809 small.bin)" = 300000 ]'
kill -TERM $VP; for i in $(seq 1 100); do kill -0 $VP 2>/dev/null || break; sleep 0.2; done
check "node token never appears in the log after the restart" '! grep -q "e2e-token" "$W/v2node.log"'
echo; echo "$pass passed, $fail failed"
if [ $fail -ne 0 ]; then echo "--- v2node log (tail) ---"; tail -n 40 "$W/v2node.log"; fi
[ $fail -eq 0 ]
