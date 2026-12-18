# v2node rework: stable Xray core, efficiency and security

Branch `rework/xray-26.11.9`, based on `wyx2685/v2node@17525a0`.
The panel API (`/api/v1/server/UniProxy/*`, `/api/v2/server/config`) is
unchanged, so this works with the existing modified V2Board.

## 1. Core: Xray-core v26.11.9 (latest stable)

Upstream v2node pointed at `wyx2685/xray-core@8b958a12`, which is not a
release: it is upstream `main` from 8 Dec 2026 (63 unreleased commits past
v26.11.9, some of them breaking) plus the fork's protocol code.

Now: `third_party/xray-core` = v26.11.9 + backported server crash/security
fixes + the fork's AnyTLS/TUIC/Shadowsocks code. `third_party/reality` =
upstream REALITY pinned by v26.11.9 + the fork's X25519 compatibility patch.
See `third_party/README.md` for the exact commit list.

What this changes in practice:

- Panel-provided custom outbounds in the older nested `vnext`/`servers`
  format build again (unreleased `main` rejects them).
- The `block` outbound is the stable `blackhole` outbound again.
- REALITY gains two upstream fixes the fork was missing (bounded probe
  handshakes, empty-SNI detection).
- Go toolchain 1.27.3 -> 1.27.5 (security patch releases), in go.mod,
  Dockerfile and CI.

## 2. Correctness and revenue bugs fixed

| Problem (before) | Fix |
|---|---|
| Traffic report ignored the HTTP status: a 5xx from the panel was logged as success and the traffic was lost. Counters were also zeroed before sending, so any failed report lost it. | Status checked; counters drained with an atomic swap; a batch is kept and resent when the panel certainly did not apply it (error status, connection failure). Verified end to end: 2 forced 500s, then all 25.3 MB reported. The original binary reported 0 bytes in the same test. |
| Every reload and every restart (SIGTERM) discarded up to one push interval of traffic for all users. | Controllers flush traffic on close; SIGTERM shuts down cleanly. |
| Traffic counted since the last push for a deleted user was dropped. | Carried over and reported on the next push. |
| `Load()` then `Store(0)` on counters lost bytes counted in between; two first connections on an inbound could each create a counter and lose one. | `Swap(0)` and `LoadOrStore`. |
| A removed user's downloads kept streaming (only the upload direction was closed, and not at all for VLESS/VMess/Trojan/SS on stable cores). | Both directions are interrupted for every protocol. Verified: VLESS and SS downloads cut within one pull interval, traffic up to the cut billed. |
| Panel returning an empty user list was treated as "no change", so every user stayed active. | 304 and an empty list are distinguished; an empty list removes the users. |
| One user the core rejected (or a short SS-2022 key, which panicked) failed the whole add; the rest of the sync was skipped. | Per-user errors; failed users are retried on the next sync. |
| Limiter wrote plain maps (`AliveList`, `UUIDtoUID`) that connection goroutines read concurrently, which can kill the process with "concurrent map read and map write". | Atomic snapshots and copy-on-write entries; covered by a `-race` stress test. |
| An expired dynamic speed limit deleted the user's limit entry, after which all their connections were rejected. | Falls back to the user's base limit. |
| Any task error stopped that periodic task forever (e.g. cert renewal after one failure). | Errors are logged and the schedule continues. |
| A single slow panel response (task timeout) restarted the whole core, dropping every connection. | Reload only after 3 consecutive timeouts. |
| Reload stopped the running core first, then parsed the config; a typo or panel outage took the node down (then `Panic`). | Config and node info are loaded first; on failure the node keeps running. |
| Config watcher watched the file inode, so editors and scripts that replace the file silently ended the watch; it also re-parsed the config racing the main goroutine. | Watches the directory, debounced; SIGHUP also reloads. |
| Log output set to a nil file when it could not be opened. | Keeps the current output. |
| Missing `base_config` panicked; a body that failed to parse was cached as "unchanged" and never retried. | Defaults (60 s, minimum 5 s) and the hash/ETag are only stored after a successful parse. |

## 3. Security

- **Node token no longer leaks into logs.** It travels as a query parameter
  and Go's `url.Error` printed the full URL on every network error.
- **Private keys written 0600** (ACME certificate key, ACME account key, self
  signed key); existing v2node-managed key files are tightened on start.
  Writes are atomic, so the hourly reload never reads a half-written file.
- **ECDSA P-256** for ACME and self-signed certificates instead of RSA-2048:
  about 14x cheaper per TLS handshake on this CPU (40,410 vs 2,777
  signatures/s per core). Renewal triggers at one third of lifetime left, so
  shorter-lived certificates keep working.
- **No automatic retry of POSTs** (traffic/online reports), which could make
  the panel count the same traffic twice.
- **Data race fixed in the core's TLS certificate hot-reload** (handshakes vs
  the reload ticker). The hourly OCSP fetch is no longer requested: Let's
  Encrypt ended OCSP in 2025, so it only produced warnings.
- Hysteria2 obfs password is JSON-encoded (a quote or backslash used to break
  or inject into the config).
- Config validation (ApiHost URL, NodeID, ApiKey); warning when the panel URL
  is plain `http://` or `config.json` is world-readable.
- pprof served from its own mux on loopback with a header timeout.
- Install script: SHA-256 verification against the release `.dgst`
  (`--no-verify` to skip), download failures detected (the old `curl | pv`
  checked pv's exit code), `config.json` created 0600, the management script
  is fetched with `-f` (no more saving a 404 page as `/usr/bin/v2node`),
  systemd unit gets `NoNewPrivileges`, `PrivateTmp` and kernel/cgroup
  protections plus `ExecReload`, and the third-party install counter
  (`api.v-50.me`, which learned every node's IP) is removed.
- `v2node.sh`: no more `wget --no-check-certificate` for a script run as root;
  URLs point at `main` (the repo has no `master` branch).
- Note: Xray v26.11.9's freedom outbound blocks private and loopback
  destinations by default, so users cannot reach the node's local network or
  cloud metadata endpoints. Panel `default_out` routes with `finalRules` can
  allow specific ranges.

## 4. Build and CI

- `Dockerfile`: Go 1.27.5, dependency layer cached, `-trimpath -s -w`,
  pinned Alpine.
- Release workflow triggers on `main` (it listened to a non-existent
  `master`), and builds only after `go vet`, `go test -race` and
  `govulncheck` pass. CodeQL moved to `main` and `codeql-action@v4` (v2 was
  retired).

## 5. Tests added

`go test -race ./...` covers the panel client (token redaction, status
handling, 304 vs empty list, msgpack), counters (no lost bytes under
concurrency), limiter (device limit, expiry, race stress), traffic batching
and restore, user diffing, task scheduling, atomic file writes, renewal
timing, and starts every node type the panel can send (VLESS TCP/REALITY/
WS+TLS/XHTTP, VMess gRPC, Trojan TLS, SS AEAD/2022, Hysteria2, TUIC, AnyTLS)
on the bundled core with users added and removed.

## 6. Not changed, worth considering

- The v1/v2 panel API sends the node token as a URL query parameter. Done
  for panels with the Relaylinx overlay: the v3 node API (section 7) puts it
  in the Authorization header. Plain V2Board panels still need v1/v2.
- Xray's certificate reload ticker goroutine is never stopped when an inbound
  is removed, so each reload leaves one idle goroutine per certificate.
  Harmless at normal reload rates; an upstream fix would need a lifecycle hook.
- `go mod tidy` could not be run in the build environment; run it once with
  the normal Go proxy and review the go.sum diff.

## 7. Relaylinx node API v3

Branch `feat/node-api-v3`. The panel side is `docs/node-api-v3.md` and
`packages/relaylinx-core/openapi/node-v3.yaml` in `relaylinx-panel`. v1/v2
keep working unchanged against a plain V2Board.

### What v3 changes

| | v1/v2 | v3 |
|---|---|---|
| Node token | `?token=` in every URL (access logs, proxy logs) | `Authorization: Bearer`, plus `X-Node-Id` and `X-Node-Type: v2node`; a `?token=` is refused |
| Config, users, alive list | `/api/v2/server/config`, `/api/v1/server/UniProxy/{user,alivelist}` | `/api/v3/node/{config,users,alivelist}`, same bodies byte for byte, same ETag/304/msgpack handling (the config 304 now matches) |
| Traffic | one POST; an ambiguous failure (timeout after sending, reset connection) drops the traffic so it is never counted twice | batches with a `batch_id`, written to disk first and resent with the same id until the panel confirms them; the panel counts an id once |
| Online IPs | `{uid: [ip, ...]}` | `{"online": [{"user_id", "ips"}]}` |

### Choosing the API (`ApiVersion`, per node)

- `auto` (default): on the first request the node reads `GET /api/v3/meta`
  (no token). `node-v3` in `data.features` means v3; a 404, another status,
  or no `node-v3` means v1/v2. A panel that cannot answer (network error,
  timeout, 408, 429, 5xx) leaves the previous decision in place (v1/v2 at
  first) and is asked again after a minute. A clear answer is rechecked every
  hour, and a v3 route answering 404 without the v3 error body (the overlay
  was removed or `RELAYLINX_NODE_API=false`) triggers a recheck right away,
  at most once a minute; when v3 is gone the request is repeated on v1/v2. A
  404 `node_not_found` is a setup error, not a missing API.
- `v1`: always v1/v2, exactly as before; meta is never read.
- `v3`: always v3; never falls back.

The v1/v2 and v3 routes share the ETag and body-hash state, so switching in
auto mode neither reloads the node nor resends the user list.

### Code layout

- `api/v2board/api.go`: `panel.API`, the interface `node/` uses (`GetNodeInfo`,
  `ForgetNodeInfo`, `GetUserList`, `GetUserAlive`, `ReportUserTraffic`,
  `RetryPendingTraffic`, `ReportNodeOnlineUsers`). `*panel.Client` implements
  it for both APIs and picks one per call.
- `api/v2board/detect.go`: meta probe and the auto-mode state.
- `api/v2board/v3.go`: v3 routes and the header-auth request helper (the token
  is added per request, so the meta probe goes out without it).
- `api/v2board/traffic.go`: v1 push (unchanged), v3 batching, spool drain,
  answer handling, backoff.
- `common/spool`: the disk spool (stdlib only).
- `node/user.go`: `pushUserTraffic` asks `panel.Undelivered(err, traffic)`
  what goes back into the counters. On v1/v2 that is the old
  `RequestNotDelivered` rule; on v3 only traffic that could not be written to
  disk. With no new traffic it calls `RetryPendingTraffic`. `Controller.Start`
  also calls it once at start (in the background), so batches left by the last
  run go out right away.

### The spool

```
<SpoolDir>/<panel host>-<NodeID>/
  pending/<created, 20-digit Unix ns>-<batch id>.json
  dead-letter/<same name>
  dead-letter/<same name>.reason
```

- `SpoolDir` (top level) defaults to `spool` next to the config file
  (`/etc/v2node/spool` for the standard install; inside the Docker volume for
  the image). The node folder is the panel's host (lower case, plus any path)
  and the node id, e.g. `panel.example.com-12`; the scheme is left out so an
  http to https move keeps the folder. The folder is created the first time
  v3 is used; a v1/v2 node gets no new files.
- A batch file is JSON: `format` (1), `batch_id`, `generated_at`, the panel
  and node id (for whoever reads a dead letter; not sent), and `traffic`
  (`user_id`, `u`, `d`). It is written to a temporary file, fsynced, renamed,
  and the folder fsynced; it is never changed afterwards. Directories are
  0700, files 0600.
- Batch ids are random version 4 UUIDs. More than 10,000 users in one report
  (the panel's default limit) are cut into several batches.
- Batches go out oldest first. A batch that is not confirmed ends the round;
  a round stops after 30 seconds (or half of the task's remaining time), so a
  backlog never makes the report task time out.
- On start, temporary files are removed (never sent, so never counted) and an
  interrupted split is finished or undone.
- Batches older than 7 days are moved to `dead-letter/` (the panel forgets
  batch ids after 30 days and would count a later resend again), then the
  oldest batches while `pending/` is over `SpoolMaxMB` (default 256 MB). Each
  move is logged at error level with `TRAFFIC NOT COUNTED`, the batch id and
  its totals. Nothing is ever deleted from `dead-letter/` by v2node.
- If a batch cannot be written (disk full, permissions), the traffic goes back
  into the counters and the next report tries again.
- Folders under `SpoolDir` that still hold batches but match no configured
  node (ApiHost or NodeID changed) are logged at start. Nothing sends from
  them; move their `pending/` files into the right node's `pending/` if they
  belong to the same panel node.
- One process per spool folder: two v2node processes sharing a `SpoolDir`
  would send the same batches (harmless on v3, wasteful).

### Panel answers to `POST /api/v3/node/traffic`

| Answer | Action |
|---|---|
| 200 `accepted`, 202 `deferred`, 200 `duplicate` (any 2xx) | delete the batch |
| 409 `batch_conflict`, 422 | move to `dead-letter/`, log at error level; never resent |
| 413 | split in two with ids `<id>-1` and `<id>-2` (deterministic, so a split redone after a crash produces duplicates, not double counts), send the halves next |
| 400, 401, 404 `node_not_found`, any other unexpected status | keep, retry every 5 minutes, log at error level |
| 404 without a v3 body | auto: recheck meta, retry in a minute; forced v3: as 400 |
| timeout, reset connection, 408, 429, 5xx | keep, resend the same batch: 2 s, 4 s, 8 s ... capped at 5 minutes, plus or minus 25% jitter, at least `Retry-After` (up to an hour) |

POSTs are never retried automatically by the HTTP client on either API: on v3
it would be safe, but the spool already resends, and an automatic retry would
double how long a report can hang on a panel that does not answer.

When auto mode falls back to v1/v2, batches already on disk stay there (they
are not sent through v1/v2), are still dead-lettered after 7 days, and are
logged once an hour; they go out when the panel offers v3 again. New traffic
goes through v1/v2 meanwhile.

### Tests

- `common/spool`: write, list, load, remove; ordering; crash leftovers;
  interrupted split; dead-letter and reason file; 7-day and size limits;
  restart; orphan folders; concurrent writes.
- `api/v2board`: v3 headers and no token in any URL; conditional reads and
  msgpack on v3; the answer table above, end to end through the spool
  (including a dropped connection after the panel read the batch); 413
  splitting; expiry; size cap; spool write failure; backoff; no automatic POST
  retry. Detection: meta offers v3, 404, no feature, HTML, 5xx (retry in a
  minute), hourly recheck, forced modes never read meta, v3 routes vanishing
  (fallback and repeat on v1/v2), `node_not_found` not treated as a missing
  API, spooled batches never sent through v1/v2 and sent once v3 returns.
- `node`: a timeout after sending is resent with the same batch id on v3, and
  dropped on v1/v2 as before; an error status is kept on v1/v2; a batch left
  by a previous run is sent by the next.
- `conf`: `ApiVersion` parsing, `SpoolDir` resolution, `SpoolMaxMB`.
- `test/e2e/run.sh`: a second mock panel with the v3 node API (node 3).
  Checks detection, no v1 request and no refused request on that node, a 503
  then a lost answer (resent with the same id, counted once), the v3 online
  report body, batches kept on disk across SIGTERM and sent by the next start.
