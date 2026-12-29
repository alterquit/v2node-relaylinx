#!/bin/bash

red='\033[0;31m'
green='\033[0;32m'
yellow='\033[0;33m'
plain='\033[0m'

cur_dir=$(pwd)

# GitHub repository that hosts the releases and scripts (override with V2NODE_REPO=owner/name)
REPO="${V2NODE_REPO:-alterquit/v2node-relaylinx}"

# check root
[[ $EUID -ne 0 ]] && echo -e "${red}错误：${plain} 必须使用root用户运行此脚本！\n" && exit 1

# check os
if [[ -f /etc/redhat-release ]]; then
    release="centos"
elif cat /etc/issue | grep -Eqi "alpine"; then
    release="alpine"
elif cat /etc/issue | grep -Eqi "debian"; then
    release="debian"
elif cat /etc/issue | grep -Eqi "ubuntu"; then
    release="ubuntu"
elif cat /etc/issue | grep -Eqi "centos|red hat|redhat|rocky|alma|oracle linux"; then
    release="centos"
elif cat /proc/version | grep -Eqi "debian"; then
    release="debian"
elif cat /proc/version | grep -Eqi "ubuntu"; then
    release="ubuntu"
elif cat /proc/version | grep -Eqi "centos|red hat|redhat|rocky|alma|oracle linux"; then
    release="centos"
elif cat /proc/version | grep -Eqi "arch"; then
    release="arch"
else
    echo -e "${red}未检测到系统版本，请联系脚本作者！${plain}\n" && exit 1
fi

########################
# 参数解析
########################
VERSION_ARG=""
NO_VERIFY=false
API_HOST_ARG=""
NODE_ID_ARG=""
API_KEY_ARG=""

parse_args() {
    while [[ $# -gt 0 ]]; do
        case "$1" in
            --api-host)
                API_HOST_ARG="$2"; shift 2 ;;
            --node-id)
                NODE_ID_ARG="$2"; shift 2 ;;
            --api-key)
                API_KEY_ARG="$2"; shift 2 ;;
            --no-verify)
                NO_VERIFY=true; shift ;;
            -h|--help)
                echo "用法: $0 [版本号] [--api-host URL] [--node-id ID] [--api-key KEY] [--no-verify]"
                exit 0 ;;
            --*)
                echo "未知参数: $1"; exit 1 ;;
            *)
                # 兼容第一个位置参数作为版本号
                if [[ -z "$VERSION_ARG" ]]; then
                    VERSION_ARG="$1"; shift
                else
                    shift
                fi ;;
        esac
    done
}

arch=$(uname -m)

if [[ $arch == "x86_64" || $arch == "x64" || $arch == "amd64" ]]; then
    arch="64"
elif [[ $arch == "aarch64" || $arch == "arm64" ]]; then
    arch="arm64-v8a"
elif [[ $arch == "s390x" ]]; then
    arch="s390x"
else
    arch="64"
    echo -e "${red}检测架构失败，使用默认架构: ${arch}${plain}"
fi

if [ "$(getconf WORD_BIT)" != '32' ] && [ "$(getconf LONG_BIT)" != '64' ] ; then
    echo "本软件不支持 32 位系统(x86)，请使用 64 位系统(x86_64)，如果检测有误，请联系作者"
    exit 2
fi

# os version
if [[ -f /etc/os-release ]]; then
    os_version=$(awk -F'[= ."]' '/VERSION_ID/{print $3}' /etc/os-release)
fi
if [[ -z "$os_version" && -f /etc/lsb-release ]]; then
    os_version=$(awk -F'[= ."]+' '/DISTRIB_RELEASE/{print $2}' /etc/lsb-release)
fi

if [[ x"${release}" == x"centos" ]]; then
    if [[ ${os_version} -le 6 ]]; then
        echo -e "${red}请使用 CentOS 7 或更高版本的系统！${plain}\n" && exit 1
    fi
    if [[ ${os_version} -eq 7 ]]; then
        echo -e "${red}注意： CentOS 7 无法使用hysteria1/2协议！${plain}\n"
    fi
elif [[ x"${release}" == x"ubuntu" ]]; then
    if [[ ${os_version} -lt 16 ]]; then
        echo -e "${red}请使用 Ubuntu 16 或更高版本的系统！${plain}\n" && exit 1
    fi
elif [[ x"${release}" == x"debian" ]]; then
    if [[ ${os_version} -lt 8 ]]; then
        echo -e "${red}请使用 Debian 8 或更高版本的系统！${plain}\n" && exit 1
    fi
fi

install_base() {
    # 优化版本：批量检查和安装包，减少系统调用
    need_install_apt() {
        local packages=("$@")
        local missing=()
        
        # 批量检查已安装的包
        local installed_list=$(dpkg-query -W -f='${Package}\n' 2>/dev/null | sort)
        
        for p in "${packages[@]}"; do
            if ! echo "$installed_list" | grep -q "^${p}$"; then
                missing+=("$p")
            fi
        done
        
        if [[ ${#missing[@]} -gt 0 ]]; then
            echo "安装缺失的包: ${missing[*]}"
            apt-get update -y >/dev/null 2>&1
            DEBIAN_FRONTEND=noninteractive apt-get install -y "${missing[@]}" >/dev/null 2>&1
        fi
    }

    need_install_yum() {
        local packages=("$@")
        local missing=()
        
        # 批量检查已安装的包
        local installed_list=$(rpm -qa --qf '%{NAME}\n' 2>/dev/null | sort)
        
        for p in "${packages[@]}"; do
            # RHEL 9 系可能装的是 curl-minimal，它与 curl 冲突，会让整个安装失败
            [[ "$p" == curl ]] && command -v curl >/dev/null && continue
            if ! echo "$installed_list" | grep -q "^${p}$"; then
                missing+=("$p")
            fi
        done
        
        if [[ ${#missing[@]} -gt 0 ]]; then
            echo "安装缺失的包: ${missing[*]}"
            yum install -y "${missing[@]}" >/dev/null 2>&1
        fi
    }

    need_install_apk() {
        local packages=("$@")
        local missing=()
        
        # 批量检查已安装的包
        local installed_list=$(apk info 2>/dev/null | sort)
        
        for p in "${packages[@]}"; do
            if ! echo "$installed_list" | grep -q "^${p}$"; then
                missing+=("$p")
            fi
        done
        
        if [[ ${#missing[@]} -gt 0 ]]; then
            echo "安装缺失的包: ${missing[*]}"
            apk add --no-cache "${missing[@]}" >/dev/null 2>&1
        fi
    }

    # 一次性安装所有必需的包
    if [[ x"${release}" == x"centos" ]]; then
        # 检查并安装 epel-release
        if ! rpm -q epel-release >/dev/null 2>&1; then
            echo "安装 EPEL 源..."
            yum install -y epel-release >/dev/null 2>&1
        fi
        need_install_yum wget curl unzip tar cronie socat ca-certificates pv
        update-ca-trust force-enable >/dev/null 2>&1 || true
    elif [[ x"${release}" == x"alpine" ]]; then
        need_install_apk wget curl unzip tar socat ca-certificates pv
        update-ca-certificates >/dev/null 2>&1 || true
    elif [[ x"${release}" == x"debian" ]]; then
        need_install_apt wget curl unzip tar cron socat ca-certificates pv
        update-ca-certificates >/dev/null 2>&1 || true
    elif [[ x"${release}" == x"ubuntu" ]]; then
        need_install_apt wget curl unzip tar cron socat ca-certificates pv
        update-ca-certificates >/dev/null 2>&1 || true
    elif [[ x"${release}" == x"arch" ]]; then
        echo "更新包数据库..."
        pacman -Sy --noconfirm >/dev/null 2>&1
        # --needed 会跳过已安装的包，非常高效
        echo "安装必需的包..."
        pacman -S --noconfirm --needed wget curl unzip tar cronie socat ca-certificates pv >/dev/null 2>&1
    fi
}

# 0: running, 1: not running, 2: not installed
check_status() {
    if [[ ! -f /usr/local/v2node/v2node ]]; then
        return 2
    fi
    if [[ x"${release}" == x"alpine" ]]; then
        temp=$(service v2node status | awk '{print $3}')
        if [[ x"${temp}" == x"started" ]]; then
            return 0
        else
            return 1
        fi
    else
        temp=$(systemctl status v2node | grep Active | awk '{print $3}' | cut -d "(" -f2 | cut -d ")" -f1)
        if [[ x"${temp}" == x"running" ]]; then
            return 0
        else
            return 1
        fi
    fi
}

generate_v2node_config() {
        local api_host="$1"
        local node_id="$2"
        local api_key="$3"

        mkdir -p /etc/v2node >/dev/null 2>&1
        cat > /etc/v2node/config.json <<EOF
{
    "Log": {
        "Level": "warning",
        "Output": "",
        "Access": "none"
    },
    "Nodes": [
        {
            "ApiHost": "${api_host}",
            "NodeID": ${node_id},
            "ApiKey": "${api_key}",
            "Timeout": 15
        }
    ]
}
EOF
        # 配置文件包含节点通讯密钥，仅 root 可读
        chmod 600 /etc/v2node/config.json
        echo -e "${green}V2node 配置文件生成完成,正在重新启动服务${plain}"
        if [[ x"${release}" == x"alpine" ]]; then
            service v2node restart
        else
            systemctl restart v2node
        fi
        sleep 2
        echo -e ""
        if check_status; then
            echo -e "${green}v2node 重启成功${plain}"
        else
            echo -e "${red}v2node 可能启动失败，请使用 v2node log 查看日志信息${plain}"
        fi
}

# 第一次安装时一并装好更新程序（script/updater.sh），以后在面板里就能更新这台服务器。
# 只有开启了这个功能的面板，对没有密钥的提问回答 401；其他面板回答 404，什么都不安装。
setup_updater() {
    local host="${1%/}" script code
    [[ "$host" == https://* && -d /run/systemd/system ]] || return 0
    code=$(curl -s -m 10 -o /dev/null -w '%{http_code}' -X POST "$host/api/v3/node/update")
    [[ "$code" == 401 ]] || return 0
    echo -e "${green}面板可以更新这台服务器上的 v2node，正在安装更新程序...${plain}"
    script=$(mktemp)
    if curl -fLs -o "$script" "https://raw.githubusercontent.com/${REPO}/main/script/updater.sh" && bash "$script" install; then
        echo "不需要的话，可以运行 v2node-updater uninstall 卸载"
    else
        echo -e "${yellow}更新程序没有装好，v2node 不受影响。需要时再运行：${plain}"
        echo "bash <(curl -fLs https://raw.githubusercontent.com/${REPO}/main/script/updater.sh) install"
    fi
    rm -f "$script"
}

# 下载发布包并用发布附带的 .dgst 文件校验 SHA-256
# 之前 `curl | pv` 的退出码是 pv 的，下载失败（例如 404）也会被当作成功
download_and_verify() {
    local url="$1" out="$2"
    curl -fsSL "$url" | pv -s 30M -W -N "下载进度" > "$out"
    if [[ ${PIPESTATUS[0]} -ne 0 || ! -s "$out" ]]; then
        return 1
    fi
    if [[ "$NO_VERIFY" == true ]]; then
        echo -e "${yellow}已跳过 SHA-256 校验 (--no-verify)${plain}"
        return 0
    fi
    local expected actual
    expected=$(curl -fsSL "${url}.dgst" | grep -iE '^SHA(2-)?256' | head -n1 | awk '{print $NF}')
    if [[ -z "$expected" ]]; then
        echo -e "${red}无法获取校验文件 ${url}.dgst，如确认来源可信可加 --no-verify 跳过${plain}"
        return 1
    fi
    actual=$(sha256sum "$out" | awk '{print $1}')
    if [[ "${expected,,}" != "${actual,,}" ]]; then
        echo -e "${red}SHA-256 校验失败：期望 ${expected}，实际 ${actual}${plain}"
        rm -f "$out"
        return 1
    fi
    echo -e "${green}SHA-256 校验通过${plain}"
    return 0
}

# 新版本先放在 NEW_DIR，确认可用后才替换 APP_DIR；旧版本留在 OLD_DIR，直到新版本运行正常
APP_DIR=/usr/local/v2node
NEW_DIR=/usr/local/v2node.new
OLD_DIR=/usr/local/v2node.old
if [[ x"${release}" == x"alpine" ]]; then
    UNIT_FILE=/etc/init.d/v2node
else
    UNIT_FILE=/etc/systemd/system/v2node.service
fi

# 替换之前出错：什么都没有改动，正在运行的 v2node 不受影响
give_up() {
    echo -e "${red}$1${plain}"
    rm -rf "$NEW_DIR" /etc/v2node/geoip.dat.new /etc/v2node/geosite.dat.new
    if [[ -f "$APP_DIR/v2node" ]]; then
        echo -e "${yellow}原有的 v2node 没有改动${plain}"
    fi
    exit 1
}

restart_service() {
    if [[ x"${release}" == x"alpine" ]]; then
        service v2node restart
    else
        systemctl daemon-reload
        systemctl restart v2node
    fi
}

# 启动失败的 v2node 会退出并等待自动重启，所以连续观察 15 秒
stays_up() {
    local i
    for ((i = 0; i < 15; i++)); do
        sleep 1
        check_status || return 1
    done
    return 0
}

roll_back() {
    rm -rf "$APP_DIR"
    mv "$OLD_DIR" "$APP_DIR"
    [[ -f "$APP_DIR/service.bak" ]] && mv -f "$APP_DIR/service.bak" "$UNIT_FILE"
    restart_service
}

install_v2node() {
    local version_param="$1"
    rm -rf "$NEW_DIR"
    mkdir -p "$NEW_DIR" /etc/v2node || give_up "无法创建目录，请检查磁盘空间"
    cd "$NEW_DIR" || give_up "无法进入 $NEW_DIR"

    if  [[ -z "$version_param" ]] ; then
        last_version=$(curl -Ls "https://api.github.com/repos/${REPO}/releases/latest" | grep '"tag_name":' | sed -E 's/.*"([^"]+)".*/\1/')
        if [[ ! -n "$last_version" ]]; then
            give_up "检测 v2node 版本失败，可能是超出 Github API 限制，请稍后再试，或手动指定 v2node 版本安装"
        fi
        echo -e "${green}检测到最新版本：${last_version}，开始安装...${plain}"
        url="https://github.com/${REPO}/releases/download/${last_version}/v2node-linux-${arch}.zip"
        if ! download_and_verify "$url" "$NEW_DIR/v2node-linux.zip"; then
            give_up "下载 v2node 失败，请确保你的服务器能够下载 Github 的文件，并且磁盘空间充足"
        fi
    else
        last_version="v${version_param#v}"
        url="https://github.com/${REPO}/releases/download/${last_version}/v2node-linux-${arch}.zip"
        if ! download_and_verify "$url" "$NEW_DIR/v2node-linux.zip"; then
            give_up "下载 v2node $1 失败，请确保此版本存在，并且磁盘空间充足"
        fi
    fi

    unzip -q v2node-linux.zip || give_up "解压失败，请检查磁盘空间"
    rm v2node-linux.zip -f
    chmod +x v2node
    if ! ./v2node version >/dev/null 2>&1; then
        give_up "下载的 v2node 无法在这台机器上运行（系统架构 $(uname -m)）"
    fi
    cp geoip.dat /etc/v2node/geoip.dat.new && cp geosite.dat /etc/v2node/geosite.dat.new || give_up "复制 geo 文件失败，请检查磁盘空间"

    # 先写入磁盘再替换：否则替换后几十秒内断电，新程序会变成空文件
    sync
    # 从这里开始替换。正在运行的进程不受影响，直到重启服务
    local was_running=false
    check_status && was_running=true
    mv -f /etc/v2node/geoip.dat.new /etc/v2node/geoip.dat
    mv -f /etc/v2node/geosite.dat.new /etc/v2node/geosite.dat
    if [[ -e "$APP_DIR" ]]; then
        rm -rf "$OLD_DIR"
        mv "$APP_DIR" "$OLD_DIR" || give_up "无法移动 $APP_DIR"
        [[ -f "$UNIT_FILE" ]] && cp -p "$UNIT_FILE" "$OLD_DIR/service.bak"
    fi
    mv "$NEW_DIR" "$APP_DIR"
    cd "$APP_DIR" || exit 1

    if [[ x"${release}" == x"alpine" ]]; then
        rm /etc/init.d/v2node -f
        cat <<EOF > /etc/init.d/v2node
#!/sbin/openrc-run

name="v2node"
description="v2node"

command="/usr/local/v2node/v2node"
command_args="server"
command_user="root"

pidfile="/run/v2node.pid"
command_background="yes"

depend() {
        need net
}
EOF
        chmod +x /etc/init.d/v2node
        rc-update add v2node default
        echo -e "${green}v2node ${last_version}${plain} 安装完成，已设置开机自启"
    else
        rm /etc/systemd/system/v2node.service -f
        cat <<EOF > /etc/systemd/system/v2node.service
[Unit]
Description=v2node Service
After=network.target nss-lookup.target
Wants=network.target

[Service]
User=root
Group=root
Type=simple
LimitAS=infinity
LimitRSS=infinity
LimitCORE=infinity
LimitNOFILE=999999
WorkingDirectory=/usr/local/v2node/
ExecStart=/usr/local/v2node/v2node server
ExecReload=/bin/kill -HUP \$MAINPID
Restart=always
RestartSec=10
# Hardening that keeps root and full filesystem access (panel-configured
# certificate paths can live anywhere, e.g. /root/.acme.sh) but limits what a
# compromised process could do.
NoNewPrivileges=true
PrivateTmp=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LockPersonality=true

[Install]
WantedBy=multi-user.target
EOF
        systemctl daemon-reload
        systemctl enable v2node
        echo -e "${green}v2node ${last_version}${plain} 安装完成，已设置开机自启"
    fi

    sync
    if [[ ! -f /etc/v2node/config.json ]]; then
        # 如果通过 CLI 传入了完整参数，则直接生成配置并跳过交互
        if [[ -n "$API_HOST_ARG" && -n "$NODE_ID_ARG" && -n "$API_KEY_ARG" ]]; then
            generate_v2node_config "$API_HOST_ARG" "$NODE_ID_ARG" "$API_KEY_ARG"
            echo -e "${green}已根据参数生成 /etc/v2node/config.json${plain}"
            setup_updater "$API_HOST_ARG"
            first_install=false
        else
            cp config.json /etc/v2node/
            chmod 600 /etc/v2node/config.json
            first_install=true
        fi
    else
        restart_service
        echo -e ""
        if stays_up; then
            echo -e "${green}v2node 重启成功${plain}"
        elif [[ "$was_running" == true && -f "$OLD_DIR/v2node" ]]; then
            echo -e "${red}v2node ${last_version} 启动失败，正在恢复原来的版本...${plain}"
            roll_back
            if stays_up; then
                echo -e "${yellow}已恢复原来的版本并正在运行：$("$APP_DIR/v2node" version 2>/dev/null | head -n1)${plain}"
            else
                echo -e "${red}原来的版本也没有启动，请使用 v2node log 查看日志信息${plain}"
            fi
            exit 1
        else
            echo -e "${red}v2node 可能启动失败，请使用 v2node log 查看日志信息${plain}"
        fi
        first_install=false
    fi


    if curl -fLs -o /usr/bin/v2node.new https://raw.githubusercontent.com/${REPO}/main/script/v2node.sh; then
        mv -f /usr/bin/v2node.new /usr/bin/v2node
        chmod +x /usr/bin/v2node
    else
        rm -f /usr/bin/v2node.new
        echo -e "${red}下载管理脚本失败${plain}"
    fi

    # 已安装更新程序（script/updater.sh）的服务器，一并更新它
    if [[ -f /usr/local/bin/v2node-updater ]]; then
        if curl -fLs -o /usr/local/bin/v2node-updater.new https://raw.githubusercontent.com/${REPO}/main/script/updater.sh && bash -n /usr/local/bin/v2node-updater.new; then
            chmod 755 /usr/local/bin/v2node-updater.new
            mv -f /usr/local/bin/v2node-updater.new /usr/local/bin/v2node-updater
        else
            rm -f /usr/local/bin/v2node-updater.new
        fi
    fi

    rm -rf "$OLD_DIR"
    cd "$cur_dir"
    # 只删除这个脚本自己，不碰当前目录里其他软件的 install.sh
    [[ "$(basename "$0")" == "install.sh" ]] && rm -f "$0"
    echo "------------------------------------------"
    echo -e "管理脚本使用方法: "
    echo "------------------------------------------"
    echo "v2node              - 显示管理菜单 (功能更多)"
    echo "v2node start        - 启动 v2node"
    echo "v2node stop         - 停止 v2node"
    echo "v2node restart      - 重启 v2node"
    echo "v2node status       - 查看 v2node 状态"
    echo "v2node enable       - 设置 v2node 开机自启"
    echo "v2node disable      - 取消 v2node 开机自启"
    echo "v2node log          - 查看 v2node 日志"
    echo "v2node generate     - 生成 v2node 配置文件"
    echo "v2node update       - 更新 v2node"
    echo "v2node update x.x.x - 更新 v2node 指定版本"
    echo "v2node install      - 安装 v2node"
    echo "v2node uninstall    - 卸载 v2node"
    echo "v2node version      - 查看 v2node 版本"
    echo "------------------------------------------"

    if [[ $first_install == true ]]; then
        read -rp "检测到你为第一次安装 v2node，是否自动生成 /etc/v2node/config.json？(y/n): " if_generate
        if [[ "$if_generate" =~ ^[Yy]$ ]]; then
            # 交互式收集参数，提供示例默认值
            read -rp "面板API地址[格式: https://example.com/]: " api_host
            api_host=${api_host:-https://example.com/}
            read -rp "节点ID: " node_id
            node_id=${node_id:-1}
            read -rp "节点通讯密钥: " api_key

            # 生成配置文件（覆盖可能从包中复制的模板）
            generate_v2node_config "$api_host" "$node_id" "$api_key"
            setup_updater "$api_host"
        else
            echo "${green}已跳过自动生成配置。如需后续生成，可执行: v2node generate${plain}"
        fi
    fi
}

parse_args "$@"
echo -e "${green}开始安装${plain}"
install_base
install_v2node "$VERSION_ARG"
