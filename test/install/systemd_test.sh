#!/bin/bash
# script/updater.sh on a real machine: real systemd, a real v2node installed
# from its release, and an update to the next release. It installs software and
# changes services, so it runs only on GitHub's throwaway machines
# (.github/workflows/scripts.yml).
#
#   sudo --preserve-env=GITHUB_ACTIONS test/install/systemd_test.sh <version> <newer version>
set -u
[[ "${GITHUB_ACTIONS:-}" == true && $EUID -eq 0 ]] || { echo "only as root on GitHub"; exit 2; }
from=$1 to=$2
top=$(realpath "$(dirname "$0")/../..")
panel=http://127.0.0.1:18080
raw=$(mktemp -d); mkdir -p "$raw/main/script"; cp "$top/script/"* "$raw/main/script/"; chmod -R a+rX "$raw"
fail=0
check() { if eval "$2"; then echo "PASS  $1"; else echo "FAIL  $1"; fail=1; fi; }
said() { curl -s $panel/state | jq -c ".updates$1"; }
# until SECONDS CONDITION
until_() { local i; for ((i = 0; i < $1; i++)); do eval "$2" && return 0; sleep 1; done; return 1; }
installed() { /usr/local/v2node/v2node version | head -n1 | awk '{print $2}'; }

python3 "$top/test/e2e/mockpanel.py" 18080 & trap 'kill %1' EXIT
until_ 10 'curl -sf $panel/state >/dev/null'

bash "$top/script/install.sh" "$from" --api-host $panel --node-id 1 --api-key e2e-token </dev/null >/tmp/install.log 2>&1 || cat /tmp/install.log
check "$from runs" '[[ $(installed) == "$from" ]] && until_ 20 "systemctl is-active -q v2node"'

pid=$(systemctl show -p MainPID --value v2node)
V2NODE_RAW="file://$raw" bash "$top/script/updater.sh" install; code=$?
check "the updater is set up, v2node was left alone" '[[ $code == 0 && $(systemctl show -p MainPID --value v2node) == "$pid" ]]'
systemd-analyze verify /etc/systemd/system/v2node-updater.{service,timer}
check "it asks by itself" 'until_ 30 "[[ \$(said \"|length\") -ge 2 ]]"'
check "and again a minute later" 'until_ 90 "[[ \$(said \"|length\") -ge 3 ]]"'
check "it says what runs" '[[ $(said "[-1]|[.nodes,.version,.running,.restarts,.job]") == "[[1],\"$from\",true,0,null]" ]]'
check "a quiet minute writes nothing into the journal" '[[ -z $(journalctl -u v2node-updater.service -q -o cat) ]]'

curl -s "$panel/control?version=$to&job=1-1" >/dev/null
check "$to is installed at the next question" 'until_ 180 "[[ \$(said \"[-1].job.state\") == *installed* ]]"'
check "it runs, and the panel has heard so" '[[ $(installed) == "$to" && $(said "[-1]|[.version,.running]") == "[\"$to\",true]" ]] && systemctl is-active -q v2node'
check "it said when it began" '[[ $(said "|map(.job.state)|unique") == "[\"installed\",\"installing\",null]" || $(said "|map(.job.state)") == *installing* ]]'

curl -s "$panel/control?version=v99.0.0&job=2-1" >/dev/null
systemctl start v2node-updater.service
check "a version that does not exist: said so, $to still runs" '[[ $(said "[-1]|[.job.id,.job.state,.job.reason,.version,.running]") == "[\"2-1\",\"failed\",\"download\",\"$to\",true]" ]]'
curl -s "$panel/control?version=$from&job=3-1" >/dev/null
systemctl start v2node-updater.service
check "an older one: refused" '[[ $(said "[-1]|[.job.reason,.version]") == "[\"not_newer\",\"$to\"]" ]]'

# A version that starts and exits: the old one comes back.
mkdir -p "$raw/v98.0.0/script"; printf 'systemctl stop v2node; systemctl start v2node; echo "back again"; exit 1\n' > "$raw/v98.0.0/script/install.sh"; chmod -R a+rX "$raw"
mkdir -p /etc/systemd/system/v2node-updater.service.d; printf '[Service]\nEnvironment=V2NODE_RAW=file://%s\n' "$raw" > /etc/systemd/system/v2node-updater.service.d/test.conf; systemctl daemon-reload
curl -s "$panel/control?version=v98.0.0&job=4-1" >/dev/null
systemctl start v2node-updater.service
check "a failed installation: the script's last line" '[[ $(said "[-1]|[.job.reason,.job.detail]") == "[\"install\",\"back again\"]" ]]'

# The machine goes down in the middle.
printf 'sleep 300\n' > "$raw/v98.0.0/script/install.sh"
curl -s "$panel/control?version=v98.0.0&job=5-1" >/dev/null
systemctl start --no-block v2node-updater.service
until_ 20 '[[ $(said "[-1].job.state") == *installing* ]]'; systemctl kill -s KILL v2node-updater.service; sleep 1
systemctl start v2node-updater.service
check "cut off in the middle: said so" '[[ $(said "[-1]|[.job.id,.job.reason]") == "[\"5-1\",\"interrupted\"]" ]]'
check "the timer goes on after that" 'systemctl is-active -q v2node-updater.timer && n=$(said "|length") && until_ 90 "[[ \$(said \"|length\") -gt $n ]]"'
check "the key is in no journal" '! journalctl -u v2node-updater.service -o cat | grep -q e2e-token'
journalctl -u v2node-updater.service -q -o cat | tail -n 20

v2node-updater uninstall
check "gone, and v2node still runs" '[[ ! -e /usr/local/bin/v2node-updater && ! -e /var/lib/v2node-updater ]] && ! systemctl is-active -q v2node-updater.timer && systemctl is-active -q v2node'
exit $fail
