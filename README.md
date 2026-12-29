# v2node (Relaylinx)
A v2board backend base on moddified xray-core. This fork runs on Xray-core v26.11.9 (stable); see REWORK.md.
一个基于修改版xray内核的V2board节点服务端。

**注意： 本项目需要搭配[修改版V2board](https://github.com/wyx2685/v2board)**

## 软件安装

### 一键安装

```
wget -N https://raw.githubusercontent.com/alterquit/v2node-relaylinx/main/script/install.sh && bash install.sh
```

带参数一次性安装（无需交互）：

```
wget -N https://raw.githubusercontent.com/alterquit/v2node-relaylinx/main/script/install.sh && bash install.sh --api-host https://面板地址 --node-id 1 --api-key 节点通讯密钥
```

### 在面板里更新（可选）

面板开启了这个功能时，第一次安装 v2node 会一并装好更新程序。已经在运行 v2node 的服务器，用 root 运行一次：

```
bash <(curl -fLs https://raw.githubusercontent.com/alterquit/v2node-relaylinx/main/script/updater.sh) install
```

之后服务器每分钟向面板（`POST {ApiHost}/api/v3/node/update`）报告一次自己的 v2node 版本；面板回答一个版本时，它就运行那个版本自带的 `install.sh`，再把结果告诉面板。面板不需要登录服务器，服务器也不用开放端口。只会安装本仓库已经发布的、比现在更新的版本，每个任务只做一次；新版本启动失败时会恢复原来的版本。

需要 systemd，以及支持这个接口的面板（没有的话安装时会提示，不会改动任何东西）。`v2node-updater status` 查看状态，`v2node-updater uninstall` 卸载；测试见 `test/install` 和 `.github/workflows/scripts.yml`。

## 发布新版本

在 GitHub 的 Actions → Build and Release → Run workflow 中填写版本号（例如 `v0.5.1`）即可，或者推送一个 `v*` 标签：

```
git tag v0.5.1 && git push origin v0.5.1
```

工作流会先运行测试，然后为所有平台构建并上传到 Releases，安装脚本会自动使用最新版本。

## 构建

需要 Go 1.27.5 或更高版本。内核源码（Xray-core v26.11.9 稳定版及 v2node 所需的 AnyTLS/TUIC 等补丁）位于 `third_party/`，说明见 `third_party/README.md`；本次改动说明见 `REWORK.md`。

``` bash
GOEXPERIMENT=jsonv2 go build -v -o build_assets/v2node -trimpath -ldflags "-X 'github.com/wyx2685/v2node/cmd.version=$version' -s -w -buildid="
```

## 测试

``` bash
GOEXPERIMENT=jsonv2 go test -race ./...
# 端到端测试（需要 v2node 与 xray 可执行文件、python3、curl）
test/e2e/run.sh ./build_assets/v2node /path/to/xray
```

## Stars 增长记录

[![Stargazers over time](https://starchart.cc/wyx2685/v2node.svg?variant=adaptive)](https://starchart.cc/wyx2685/v2node)
