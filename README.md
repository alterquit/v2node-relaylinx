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

## 节点 API v3（Relaylinx 面板）

面板装有 Relaylinx 扩展（`relaylinx-panel`）时，v2node 会自动改用 v3 节点 API：

- 节点密钥放在 `Authorization: Bearer` 请求头里，不再出现在 URL 中（v1/v2 用 `?token=`，会进访问日志）。
- 流量按批次上报，每批带随机 `batch_id`，**先写入本地磁盘再发送**，只有面板明确确认了这一批才删除。超时、连接中断、5xx、被代理替换的响应等无法确定面板是否收到的情况，用同一个 `batch_id` 重发，面板只计一次。v1/v2 遇到这种情况只能丢弃这批流量（避免重复计费）。
- 磁盘写满时批次保留在内存中继续发送，不影响计费；释放空间前不要重启 v2node。
- 未被接受的批次在磁盘上保留 7 天（且至少发送过一次），之后移入 `dead-letter/` 并以错误级别记录日志（`TRAFFIC NOT COUNTED`），不会被静默丢弃。
- 在线 IP 上报改为 `POST /api/v3/node/alive`。

配置项（均可省略）：

```json
{
    "SpoolDir": "/etc/v2node/spool",
    "SpoolMaxMB": 256,
    "Nodes": [
        {
            "ApiHost": "https://面板地址",
            "NodeID": 1,
            "ApiKey": "节点通讯密钥",
            "ApiVersion": "auto"
        }
    ]
}
```

| 配置 | 默认值 | 说明 |
|---|---|---|
| `ApiVersion`（每个节点） | `auto` | `auto`：读取面板的 `/api/v3/meta`，`features` 含 `node-v3` 时并且带密钥的 v3 请求确实可用时用 v3，否则用 v1/v2；每小时复查一次。v3 出错而 v1/v2 正常时，请求立即改走 v1/v2，连续 3 次后退回 v1/v2，10 分钟后再试。`v1`：始终用 v1/v2 接口（不读取 meta）。`v3`：始终用 v3。 |
| `SpoolDir` | 配置文件同目录下的 `spool` | 流量批次目录，相对路径以配置文件所在目录为准。每个节点一个子目录：`<SpoolDir>/<面板域名>-<NodeID>/pending/`（待发送）和 `dead-letter/`（已放弃，附 `.reason` 说明）。只在第一次使用 v3 时创建。 |
| `SpoolMaxMB` | `256` | 每个节点 `pending/` 的大小上限，超出时最旧的批次移入 `dead-letter/`。 |

注意：

- 退回 v1/v2 期间（包括设置 `"ApiVersion": "v1"`），已写入磁盘的 v3 批次不会通过 v1/v2 发送（v1 没有批次号，重发会重复计费），仍然每 5 分钟尝试发往 v3 流量接口。面板设置 `RELAYLINX_NODE_API=drain` 时会接收这些批次。
- 降级到 v0.5.0 或更早版本之前，先设置 `"ApiVersion": "v1"` 并等 `pending/` 清空：旧版本不会读取这个目录。
- 卸载会删除整个 `/etc/v2node`，包括未发送的批次。Docker 部署必须把 `/etc/v2node` 挂载为卷。
- `dead-letter/` 不会被自动清理，里面的流量面板没有计入。排除原因后，30 天内（面板的 `RELAYLINX_NODE_RETENTION_DAYS` 更小时以它为准）可以把 `.json` 文件移回 `pending/`，无需重启，无论批次多旧都会至少重发一次。
- 修改了 `ApiHost` 或 `NodeID` 后，旧目录里的批次不会再被发送，启动时会提示；如果是同一个面板节点，把旧目录 `pending/` 里的文件移到新目录的 `pending/` 下即可（同样以 30 天或面板的 `RELAYLINX_NODE_RETENTION_DAYS` 为限，更旧的不要再发，面板可能已经忘记批次号）。

如何确认在用 v3：

1. 启动日志出现 `Panel offers the v3 node API (node-v3 in /api/v3/meta); using it`（或 `ApiVersion: v3` 时的 `Using the v3 node API`）。
2. 面板访问日志里节点请求的路径是 `/api/v3/node/...`，且 URL 中没有 `token=`。
3. `ls /etc/v2node/spool/*/pending/` 平时为空；面板不可用时会有文件，恢复后自动清空。面板端可用 `php artisan relaylinx:node-push --status` 和 `/api/v3/health` 查看批次状态。
4. 面板仓库的契约测试可以对测试环境做同样的检查：`npx tsx src/cli.ts node-v3 --base https://staging.example.com --node-token "$TOKEN" --node-id 12 --node-type v2node`。

详细设计见 `REWORK.md` 第 7 节。

## 面板配置有误时

节点的新配置会先检查再生效。内核不接受的配置（例如传输协议 JSON 里的数字被面板存成了文本、端口被其他程序占用）不会影响正在运行的服务：该节点继续使用上一份可用的配置，同机其他节点不受影响，日志里会以错误级别写明原因（`The config from the panel cannot be used`，同一原因只写一次）。在面板改正后自动生效，无需重启。

启动时配置有误的节点会被跳过，其余节点正常启动；改正后自动加入。只有全部节点都无法启动时 v2node 才会退出。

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
# 包括一个提供 v3 节点 API 的模拟面板：重发同一批次、重启后补发等
test/e2e/run.sh ./build_assets/v2node /path/to/xray
```

## Stars 增长记录

[![Stargazers over time](https://starchart.cc/wyx2685/v2node.svg?variant=adaptive)](https://starchart.cc/wyx2685/v2node)
