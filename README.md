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
