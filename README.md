# v2node
A v2board backend base on moddified xray-core.
一个基于修改版xray内核的V2board节点服务端。

**注意： 本项目需要搭配[修改版V2board](https://github.com/wyx2685/v2board)**

## 软件安装

### 一键安装

```
wget -N https://raw.githubusercontent.com/wyx2685/v2node/main/script/install.sh && bash install.sh
```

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
