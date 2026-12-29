#!/bin/bash
# Lets the panel update v2node on this server.
#
# Once a minute it tells the panel which version runs here. The panel answers
# with a version when it is this server's turn; the updater then runs that
# version's own install.sh and says how it went. The panel can't make it run
# anything else: only published versions of REPO, only newer ones, each job
# once. Nothing listens on this server for it.
#
#   updater.sh install     set it up (or update it)
#   v2node-updater status  what it tells the panel, and the last update
#   v2node-updater uninstall
#
# It needs systemd, curl and jq, and a panel that answers
# POST {ApiHost}/api/v3/node/update.

REPO="${V2NODE_REPO:-alterquit/v2node-relaylinx}"
RAW="${V2NODE_RAW:-https://raw.githubusercontent.com/${REPO}}" # another one only for the tests
APP=/usr/local/v2node/v2node
CONFIG=/etc/v2node/config.json
SELF=/usr/local/bin/v2node-updater
UNIT=/etc/systemd/system/v2node-updater
STATE=/var/lib/v2node-updater
VERSION_PATTERN='^v[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}$'

umask 077
export HOME="${HOME:-/root}"
problem=""

say() {
    # Under systemd "<4>" makes it a warning, so that it passes LogLevelMax.
    [[ -n "$JOURNAL_STREAM" ]] && echo "<4>$*" || echo "$*"
}

die() {
    say "错误：$*" >&2
    exit 1
}

# Sets host, key and nodes: the first node's panel, and every node of it here.
read_config() {
    local found
    [[ -r "$CONFIG" ]] || { problem="找不到 ${CONFIG}，请先安装 v2node"; return 1; }
    found=$(jq -r '
        [to_entries[] | select(.key | ascii_downcase == "nodes") | .value[] | with_entries(.key |= ascii_downcase)]
        | .[0] as $first
        | ($first.apihost // "" | sub("/+$"; "")), ($first.apikey // ""),
          ([.[] | select(.apihost == $first.apihost and .apikey == $first.apikey) | .nodeid | tonumber | tostring] | unique | join(" "))
    ' "$CONFIG" 2>/dev/null) || { problem="读不懂 ${CONFIG}"; return 1; }
    { read -r host; read -r key; read -r -a nodes; } <<< "$found"
    if [[ -z "$host" || -z "$key" || ${#nodes[@]} -eq 0 ]]; then
        problem="${CONFIG} 里没有节点"
        return 1
    fi
    # The key goes with every question, so never over plain HTTP.
    if [[ ! "$host" =~ ^https://[^/]+ && ! "$host" =~ ^http://(127\.0\.0\.1|localhost)(:[0-9]+)?(/|$) ]]; then
        problem="面板地址 ${host} 不是 https，更新程序不会通过它工作"
        return 1
    fi
}

installed_version() {
    local v
    v=$("$APP" version 2>/dev/null | awk 'NR == 1 { print $2 }')
    [[ "$v" =~ $VERSION_PATTERN ]] && echo "$v"
}

machine_id() {
    if [[ ! "$(cat "$STATE/id" 2>/dev/null)" =~ ^[0-9a-f]{32}$ ]]; then
        mkdir -p "$STATE"
        od -An -N16 -tx1 /dev/urandom | tr -d ' \n' > "$STATE/id"
    fi
    cat "$STATE/id"
}

# What the panel is told: no address, no key.
report() {
    local running=false restarts job
    systemctl is-active --quiet v2node && running=true
    # A job file that a crash left broken is no job, or this server would never be heard of again.
    job=$(jq -cs '.[0] | select((.id | type) == "string" and (.state | type) == "string")' "$STATE/job" 2>/dev/null)
    restarts=$(systemctl show -p NRestarts v2node 2>/dev/null | sed -n 's/^NRestarts=\([0-9]\{1,9\}\)$/\1/p')
    jq -nc --arg machine "$(machine_id)" --arg nodes "${nodes[*]}" --arg version "$(installed_version)" \
        --argjson running "$running" --argjson restarts "${restarts:-0}" --argjson job "${job:-null}" \
        '{machine: $machine, nodes: ($nodes | split(" ") | map(tonumber)), version: $version, running: $running, restarts: $restarts}
         + (if $job == null then {} else {job: $job} end)'
}

# Tells the panel and sets answer. The key is given to curl through a pipe: a
# command line can be read by everybody on the server.
# head: curl before 8.4 reads an answer without a length for as long as it
# comes, --max-filesize or not, and it would all end up in memory here.
ask_panel() {
    local body id reply code quoted
    body=$(report) || { problem="无法整理要发送的内容"; return 1; }
    quoted=${key//\\/\\\\}
    quoted=${quoted//\"/\\\"}
    for id in "${nodes[@]}"; do
        reply=$(curl -sS --max-time 20 --max-filesize 65536 -w '\n%{http_code}' -A v2node-updater \
            -K <(printf 'header = "Authorization: Bearer %s"\n' "$quoted") -H "X-Node-Id: $id" -H 'X-Node-Type: v2node' \
            -H 'Content-Type: application/json' -H 'Accept: application/json' --data-binary "$body" "$host/api/v3/node/update" 2>&1 | head -c 65536)
        code=${reply##*$'\n'}
        answer=${reply%$'\n'*}
        case "$code" in
            200) jq -e '.data | type == "object"' <<< "$answer" >/dev/null 2>&1 && return 0
                 problem="面板的回答看不懂"; return 1 ;;
            401) problem="面板不接受 ${CONFIG} 里的 ApiKey"; return 1 ;;
            404) # A node that was deleted in the panel: another one can ask.
                 [[ "$(jq -r '.error.code // ""' <<< "$answer" 2>/dev/null)" == node_not_found ]] || { problem="面板没有开启节点程序更新功能"; return 1; }
                 problem="面板里没有节点 ${nodes[*]}" ;;
            000 | "") problem="连不上面板：$(head -n1 <<< "$answer" | cut -c1-200)"; return 1 ;;
            [0-9][0-9][0-9]) problem="面板回答 HTTP ${code}"; return 1 ;;
            *) problem="面板的回答看不懂"; return 1 ;; # cut off
        esac
    done
    return 1
}

# job ID STATE [REASON DETAIL]: kept on disk and told with every question, so
# that an answer the panel missed is not lost.
job() {
    jq -nc --arg id "$1" --arg state "$2" --arg reason "$3" --arg detail "$4" \
        '{id: $id, state: $state} + (if $reason == "" then {} else {reason: $reason, detail: $detail} end)' > "$STATE/job.new" \
        && sync && mv -f "$STATE/job.new" "$STATE/job" && sync
}

# Runs install.sh of the version; sets reason and detail when it fails.
install_version() {
    local version="$1" now script="$STATE/install.sh" code
    now=$(installed_version)
    if [[ -z "$now" || "$now" == "$version" || "$(printf '%s\n%s\n' "$now" "$version" | sort -V | tail -n1)" != "$version" ]]; then
        reason=not_newer detail="${now:-读不到现在的版本}"
        return 1
    fi
    # The script of that version, not of main: what was tested together.
    if ! curl -fsSL --max-time 120 -o "$script" "$RAW/$version/script/install.sh" 2> "$STATE/log" || ! bash -n "$script" 2>> "$STATE/log"; then
        reason=download detail=$(last_line)
        return 1
    fi
    (umask 022; cd / && V2NODE_REPO="$REPO" TERM="${TERM:-dumb}" timeout -k 30 960 bash "$script" "$version" < /dev/null > "$STATE/log" 2>&1)
    code=$?
    if [[ $code -ne 0 || "$(installed_version)" != "$version" ]]; then
        reason=install detail=$(last_line)
        [[ -n "$detail" ]] || detail="exit $code"
        return 1
    fi
}

last_line() {
    sed 's/\x1b\[[0-9;]*m//g; s/\\033\[[0-9;]*m//g' "$STATE/log" | tr -d '\r' | grep -v '^[[:space:]]*$' | tail -n1 | jq -Rr '.[:200]' # cut -c counts bytes on most systems
}

run() {
    local version id reason="" detail=""
    mkdir -p "$STATE"
    exec 9> "$STATE/lock"
    flock -n 9 || return 0
    read_config || die "$problem"
    # Nobody else runs, so an update that is still "installing" was cut off.
    if [[ "$(jq -r '.state' "$STATE/job" 2>/dev/null)" == installing ]]; then
        # Cut off by a reboot between the two renames of install.sh, or before the new file was on the disk: nothing
        # would run here any more. First this, then the note: with the note alone nobody would come back to it.
        if [[ ! -s "$APP" && -s /usr/local/v2node.old/v2node ]]; then
            [[ -s /usr/local/v2node.old/service.bak ]] && cp -p /usr/local/v2node.old/service.bak /etc/systemd/system/v2node.service
            rm -rf /usr/local/v2node && mv /usr/local/v2node.old /usr/local/v2node && systemctl daemon-reload && systemctl restart v2node
        fi
        job "$(jq -r '.id' "$STATE/job")" failed interrupted ""
    fi
    ask_panel || die "$problem"
    version=$(jq -r '.data.version // ""' <<< "$answer")
    id=$(jq -r '.data.job // ""' <<< "$answer")
    [[ -n "$version" ]] || return 0
    if [[ ! "$version" =~ $VERSION_PATTERN || ! "$id" =~ ^[0-9]{1,9}-[0-9]{1,4}$ ]]; then
        die "面板的回答看不懂"
    fi
    if [[ "$(jq -r '.id' "$STATE/job" 2>/dev/null)" == "$id" ]]; then
        die "任务 $id 已经做过一次，不再重复"
    fi
    say "面板要求更新到 ${version}"
    job "$id" installing || die "无法写入 $STATE"
    ask_panel || say "$problem"
    if install_version "$version" 9>&-; then
        job "$id" installed
        say "已更新到 ${version}"
    else
        job "$id" failed "$reason" "$detail"
        say "没有更新到 ${version}：${reason} ${detail}"
    fi
    ask_panel || die "$problem"
}

# Only these are installed, not all that is needed: RHEL 9 and its relatives can
# have curl from curl-minimal, and dnf then refuses everything when asked for curl.
missing_packages() {
    command -v jq >/dev/null || echo -n "jq "
    command -v curl >/dev/null || echo -n "curl "
    command -v flock >/dev/null || echo -n util-linux
}

install() {
    [[ $EUID -eq 0 ]] || die "请使用 root 运行"
    [[ -d /run/systemd/system ]] || die "更新程序需要 systemd，这台服务器没有。请继续手动更新"
    [[ -x "$APP" ]] || die "这台服务器没有安装 v2node"
    local need
    read -r -a need <<< "$(missing_packages)"
    if [[ ${#need[@]} -gt 0 ]]; then
        echo "安装 ${need[*]}..."
        if command -v apt-get >/dev/null; then
            apt-get update -y >/dev/null 2>&1; DEBIAN_FRONTEND=noninteractive apt-get install -y "${need[@]}" >/dev/null 2>&1
        elif command -v dnf >/dev/null; then
            dnf install -y "${need[@]}" >/dev/null 2>&1
        elif command -v yum >/dev/null; then
            yum install -y epel-release >/dev/null 2>&1; yum install -y "${need[@]}" >/dev/null 2>&1
        elif command -v pacman >/dev/null; then
            pacman -S --noconfirm --needed "${need[@]}" >/dev/null 2>&1
        fi
        read -r -a need <<< "$(missing_packages)"
        [[ ${#need[@]} -eq 0 ]] || die "无法安装 ${need[*]}，请手动安装后再试"
    fi
    # Asked before anything is changed: a wrong key or a panel without this
    # feature would only show in the log later.
    read_config || die "$problem"
    ask_panel || die "$problem"

    curl -fsSL --max-time 60 -o "$SELF.new" "$RAW/main/script/updater.sh" && bash -n "$SELF.new" || { rm -f "$SELF.new"; die "下载更新程序失败"; }
    chmod 755 "$SELF.new" && mv -f "$SELF.new" "$SELF" || die "无法写入 $SELF"
    cat > "$UNIT.service" <<END
[Unit]
Description=Asks the panel whether to update v2node
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
Environment=V2NODE_REPO=${REPO}
ExecStart=${SELF} run
TimeoutStartSec=20min
Nice=10
LogLevelMax=notice
END
    cat > "$UNIT.timer" <<END
[Unit]
Description=Asks the panel once a minute whether to update v2node

[Timer]
OnActiveSec=5
OnUnitInactiveSec=60
AccuracySec=5

[Install]
WantedBy=timers.target
END
    chmod 644 "$UNIT.service" "$UNIT.timer"
    systemctl daemon-reload
    systemctl enable v2node-updater.timer >/dev/null 2>&1 && systemctl restart v2node-updater.timer || die "无法启动 v2node-updater.timer"
    echo "更新程序已安装。这台服务器：节点 ${nodes[*]}，v2node $(installed_version)。以后在面板里更新即可。"
}

status() {
    echo "定时器：$(systemctl is-active v2node-updater.timer)"
    read_config || die "$problem"
    echo "面板：$host"
    echo "发送的内容：$(report)"
    [[ -f "$STATE/job" ]] && echo "上次更新的记录：$STATE/log"
    if ask_panel; then echo "面板有回答，一切正常"; else die "$problem"; fi
}

uninstall() {
    systemctl disable --now v2node-updater.timer >/dev/null 2>&1
    # An installation that is going on would put v2node back after it was removed.
    if [[ -d "$STATE" ]]; then
        exec 9> "$STATE/lock"
        flock -n 9 || { echo "正在更新 v2node，等它结束（最多 20 分钟）..."; flock -w 1200 9; }
    fi
    rm -rf "$UNIT.service" "$UNIT.timer" "$SELF" "$STATE"
    systemctl daemon-reload
    echo "更新程序已卸载，v2node 没有改动"
}

case "$1" in
    install | run | status | uninstall) "$1" ;;
    *) echo "用法: $0 install | status | uninstall"; exit 1 ;;
esac
