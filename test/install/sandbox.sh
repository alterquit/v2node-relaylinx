#!/bin/bash
# Runs "$@" as root in its own mount namespace, where /etc, /usr and /root are
# throwaway copies and curl, systemctl and sleep are stand-ins. Nothing outside
# changes. install_test.go calls it under `unshare -m`; see there.
#
# $1: folder with what curl serves (one file per URL's last part)
# $2: folder that is /result inside, for what the test looks at
set -e
serve=$(realpath "$1"); result=$(realpath "$2"); shift 2
scripts=$(realpath "$(dirname "$0")/../../script")

mount --make-rprivate /
# for script/updater.sh: a machine with systemd, and its state
mount -t tmpfs tmpfs /run && mkdir -p /run/systemd/system
mount -t tmpfs tmpfs /var/lib
box=$(mktemp -d)
mount -t tmpfs tmpfs "$box"
mkdir "$box"/{serve,result,scripts,bin}
mount --bind "$serve" "$box/serve"
mount --bind "$result" "$box/result"
mount --bind "$scripts" "$box/scripts"
for d in etc usr root; do
    mkdir "$box/$d.up" "$box/$d.work"
    mount -t overlay overlay -o "lowerdir=/$d,upperdir=$box/$d.up,workdir=$box/$d.work" "/$d"
done
export SERVE="$box/serve" RESULT="$box/result" SCRIPTS="$box/scripts" PATH="$box/bin:$PATH"

echo 'Debian GNU/Linux 12' > /etc/issue
rm -f /etc/redhat-release /etc/os-release
echo 'VERSION_ID="12"' > /etc/os-release
rm -rf /etc/v2node /usr/local/v2node /etc/systemd/system/v2node.service /usr/bin/v2node
mkdir -p /etc/systemd/system

cd "$box/bin"
cat > curl <<'STUB'
#!/bin/bash
out= url= body=
echo "$*" >> "$RESULT/curl-args"
while [[ $# -gt 0 ]]; do
    case "$1" in -o) out="$2"; shift ;; --data-binary) body="$2"; shift ;; -K) cat "$2" >> "$RESULT/curl-config"; shift ;; http*) url="$1" ;; esac
    shift
done
echo "$url" >> "$RESULT/curl"
if [[ "$url" == */api/v3/node/update && -z "$body" ]]; then # install.sh: does this panel have it?
    cat "$SERVE/probe" 2>/dev/null || printf 404
    exit 0
fi
if [[ "$url" == */api/v3/node/update ]]; then
    # The panel: answers panel.1, panel.2, ... in turn (first line the status), then "nothing to do".
    n=$(($(cat "$RESULT/asked" 2>/dev/null) + 1)); echo $n > "$RESULT/asked"
    echo "$body" >> "$RESULT/panel"
    [[ -f "$SERVE/panel.$n" ]] && { tail -n +2 "$SERVE/panel.$n"; printf '\n%s' "$(head -n1 "$SERVE/panel.$n")"; } || printf '{"data":{}}\n200'
    exit 0
fi
f="$SERVE/${url##*/}"
[[ -z "$out" ]] || : > "$out" # like curl and wget: the target is opened first
[[ -f "$f" ]] || exit 22
if [[ -n "$out" ]]; then cat "$f" > "$out"; else cat "$f"; fi
STUB
sed 's/ -o)/ -O)/; s/exit 22/exit 8/' curl > wget
cat > systemctl <<'STUB'
#!/bin/bash
echo "$*" >> "$RESULT/systemctl"
[[ "$*" != *v2node-updater* ]] || exit 0
case "$1" in
    is-active) [[ "$(cat /etc/state)" == running ]]; exit ;;
    show) echo NRestarts=2 ;;
    start|restart)
        if grep -q '^ExecStart=/usr/local/v2node/v2node server' /etc/systemd/system/v2node.service && /usr/local/v2node/v2node server; then
            echo running > /etc/state
        else
            echo auto-restart > /etc/state
        fi ;;
    stop) echo dead > /etc/state ;;
    status)
        case "$(cat /etc/state 2>/dev/null)" in
            running) echo '     Active: active (running) since now' ;;
            auto-restart) echo '     Active: activating (auto-restart) since now' ;;
            *) echo '     Active: inactive (dead)' ;;
        esac ;;
esac
STUB
printf '#!/bin/bash\n' > sleep
printf '#!/bin/bash\ncat\n' > pv
printf '#!/bin/bash\nprintf "%%s\\n" wget curl unzip tar cron socat ca-certificates pv\n' > dpkg-query
printf '#!/bin/bash\n' > update-ca-certificates
chmod +x *

cd /root
"$@"
