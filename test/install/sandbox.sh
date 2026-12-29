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
out= url=
while [[ $# -gt 0 ]]; do
    case "$1" in -o) out="$2"; shift ;; http*) url="$1" ;; esac
    shift
done
echo "$url" >> "$RESULT/curl"
f="$SERVE/${url##*/}"
[[ -z "$out" ]] || : > "$out" # like curl and wget: the target is opened first
[[ -f "$f" ]] || exit 22
if [[ -n "$out" ]]; then cat "$f" > "$out"; else cat "$f"; fi
STUB
sed 's/ -o)/ -O)/; s/exit 22/exit 8/' curl > wget
cat > systemctl <<'STUB'
#!/bin/bash
echo "$*" >> "$RESULT/systemctl"
case "$1" in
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
