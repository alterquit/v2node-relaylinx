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
| Traffic report ignored the HTTP status: a 5xx from the panel was logged as success and the traffic was lost. Counters were also zeroed before sending, so any failed report lost it. | Status checked; counters drained with an atomic swap; a batch is kept and resent when the panel certainly did not apply it (no connection, a refusal below 500, a 500 or 503 with the panel's own JSON error). Since v0.6.0 a 502, a 504 or an error page counts as "unknown": a proxy sends them also when the panel took the report and its answer got lost. That report is dropped, and the next one waits in the counters until the panel answers a read, so an outage costs one report. Verified end to end: 2 forced 500s, then all 25.3 MB reported. The original binary reported 0 bytes in the same test. |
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
| One value in a node's form the core cannot take (a number the form turned into text) ended the process, and with it every node on the server, again on every restart. | Checked next to the running core first, see "Reloads" below. |
| Connections stay open when a reload replaces the core, but their traffic was never reported after that. | The new core reads the old one's counters until its last connection has ended. Verified: a 300 MB download across two reloads, counted to the byte (before: 327 of 896 MB). |
| Config watcher watched the file inode, so editors and scripts that replace the file silently ended the watch; it also re-parsed the config racing the main goroutine. | Watches the directory, debounced; SIGHUP also reloads. |
| Log output set to a nil file when it could not be opened. | Keeps the current output. |
| Missing `base_config` panicked; a body that failed to parse was cached as "unchanged" and never retried. | Defaults (60 s, minimum 5 s) and the hash/ETag are only stored after a successful parse. |

### Reloads

All nodes of a server share one Xray core, so changing one node replaces the core for all of them
(`node/node.go`). The order is:

1. The node's monitor sees a new config and hands it over; the running controllers go on.
2. `core.Check` builds the config next to the running core: inbound, one user, DNS, outbounds, rules, and it
   opens the port if no running node holds it. Certificates are fetched here too.
3. If that fails, nothing is stopped. The reason is logged once per config, without the node token and
   without the node's keys. The node goes on with its last working config and its users stay in sync. The
   config is tried again when it changes, and by itself after 1, 2, 4 ... 30 minutes, since the cause can
   be outside the panel (a port in use, a missing certificate file). Undoing the change in the form changes nothing
   on the server.
4. Only then are the nodes stopped (each reports its traffic) and started on a new core. If one does not
   start after all, it goes back to its last working config and its new one waits an hour or for a change.
   If the core itself does not start, all go back.
5. What a node could not report, and connections still open on the old core, move to the new one
   (`core/carry.go`).

A changed config file and SIGHUP read everything again. If a node of the file gets no answer (a wrong id or
key, a panel that is down), nothing changes. On the first start such nodes, and refused ones, are left out
and tried again every minute; with no node left v2node exits, and systemd tries again.

## 3. Security

- **A REALITY node no longer forwards strangers to other sites** (v0.5.1).
  Every connection that did not sign in went to the decoy's host, whatever
  site it asked for. With a decoy on Cloudflare or another shared host the
  node was an open forwarder to all of that host's sites: traffic the panel
  does not count, sent from the node's address. Now a connection has to ask
  for one of the node's own server names; others get the refusal an ordinary
  nginx sends and nothing reaches the decoy. Customers notice nothing. See
  `third_party/README.md`; tested in `test/reality`, with a real sign-in.
  To check a node:
  `openssl s_client -connect <address>:<port> -servername www.cloudflare.com </dev/null`
  has to say `unrecognized name`, and must not show a certificate.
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

Since v0.6.0. The panel side is `docs/node-api-v3.md` and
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
  (no token). With `node-v3` in `data.features` it also makes one real v3
  request (`/api/v3/node/config`, with the token): meta is public, so it says
  nothing about a proxy that drops the Authorization header or a firewall in
  front of `/api/v3/node`. Only when that works does the node use v3. A 404,
  another status, or no `node-v3` means v1/v2. A panel that cannot answer
  (network error, timeout, 408, 429, 5xx) leaves the previous decision in
  place and is asked again after a minute; a clear answer is rechecked every
  hour, a v3 that is offered but does not work every 10 minutes.
- When v3 stops working, a read (config, users, alive list) or an online
  report that the panel answered with an error is repeated on v1/v2 at once,
  so the node never lacks users or config because of v3. After three such
  misses in a row it goes back to v1/v2. No answer at all is not v3's fault
  (v1/v2 would only wait for the same timeout), and 404 `node_not_found` is a
  setup error; neither makes it leave v3.
- When only traffic is refused, batches wait on disk. After 15 minutes of
  refusals (answers, not silence) new traffic goes through v1/v2, if v1/v2
  answers. The node returns to v3 once the waiting batches are accepted.
- `v1`: always v1/v2; meta is never read. `v3`: always v3; never falls back.

A slice of traffic is in exactly one place: a v3 batch or a v1 push. Batches
only ever go to `/api/v3/node/traffic`, whichever API new traffic uses, also
with `ApiVersion: v1` and also when meta no longer lists v3. That is how a
panel in `RELAYLINX_NODE_API=drain` gets the last ones.

The v1/v2 and v3 routes share the ETag and body-hash state, so switching in
auto mode neither reloads the node nor resends the user list.

### Code layout

- `api/v2board/api.go`: `panel.API`, the interface `node/` uses. `*panel.Client`
  implements it for both APIs and picks one per call.
- `api/v2board/detect.go`: meta probe, the check that v3 works, `callAPI` (the
  repeat on v1/v2), leaving v3.
- `api/v2board/v3.go`: v3 routes and the header-auth request helper (the token
  is added per request, so the meta probe goes out without it).
- `api/v2board/traffic.go`: v1 push (unchanged), v3 batching, spool drain,
  answer handling, backoff.
- `common/spool`: the disk spool (stdlib only).
- `node/user.go`: `pushUserTraffic` asks `panel.Undelivered(err, traffic)`
  what goes back into the counters. On v1/v2 that is the old
  `RequestNotDelivered` rule; on v3 only what the spool did not take. With no
  new traffic it calls `RetryPendingTraffic`; `Controller.Start` calls it once
  too, so batches left by the last run go out right away.

### The spool

```
<SpoolDir>/<panel host>-<NodeID>/
  pending/<created, 20-digit Unix ns>-<batch id>.json
  dead-letter/<same name>
  dead-letter/<same name>.reason
```

- `SpoolDir` (top level) defaults to `spool` next to the config file
  (`/etc/v2node/spool` for the standard install). In Docker, `/etc/v2node` must
  be a volume, or recreating the container loses what waits. The node folder is
  the panel's host and the node id; the scheme is left out so an http to https
  move keeps the folder. It is created the first time v3 is used.
- A batch file is JSON, written to a temporary file, fsynced, renamed, and the
  folder fsynced; it is never changed afterwards. Folders are 0700 (tightened
  when they exist with more), files 0600.
- Batch ids are random version 4 UUIDs. More than 10,000 users in one report
  (the panel's default limit) are cut into several batches.
- Batches go out oldest first, one after the other. One that is not confirmed
  ends the round, so the panel only ever has to remember a node's last few ids.
  A round stops after 30 seconds (or half of the task's remaining time).
- **The disk does not take a batch** (full, read-only, no permission): it stays
  in memory with its id and is sent from there. Every round tries the disk
  again. At most 2000 batches; beyond that the traffic goes back into the
  counters. What is still only in memory when v2node stops is logged as lost.
- **A batch file cannot be read**: only a file that is readable and does not hold
  a batch goes to `dead-letter/`. Too many open files or an I/O error leaves it
  pending.
- **Age**: batches older than 7 days are set aside, but only once this process
  has had the batch for an hour and has sent it at least once. A server that was
  off for ten days sends what it has, a batch moved back from `dead-letter/` gets
  its chance without a restart, and a clock that is wrong at boot throws nothing
  away. The age of a batch cut by this process comes from the monotonic clock,
  so an NTP step does not change it.
- **Size**: over `SpoolMaxMB` (default 256 MB) the oldest are set aside.
- Setting aside is logged at error level with `TRAFFIC NOT COUNTED`, the batch id
  and its totals. Nothing is ever deleted from `dead-letter/` by v2node. A dead
  letter may be moved back into `pending/` within 30 days of its date (fewer if
  the panel's `RELAYLINX_NODE_RETENTION_DAYS` is lower, 21 at least): the panel
  still knows whether it had it. The same holds for moving batches between node
  folders.
- On start, temporary files are removed (never sent, so never counted) and an
  interrupted split is finished or undone.
- Folders under `SpoolDir` that still hold batches but match no configured
  node (ApiHost or NodeID changed) are logged at start.
- Two v2node processes on one folder send the same batches; the panel counts
  them once.

### Panel answers to `POST /api/v3/node/traffic`

A batch leaves the spool only on an answer that is certainly the panel's own.

| Answer | Action |
|---|---|
| 200 whose body names this `batch_id` with `accepted` or `duplicate` | delete the batch |
| any other 2xx (a login page, a proxy, half a body) | keep, resend as after a timeout |
| 409, 422 with a v3 error code | `dead-letter/`, log at error level; never resent |
| 413 | split in two with ids `<id>-1` and `<id>-2`, send the halves next. The panel answers `duplicate` to a half whose whole batch it has |
| 400, 401, 404 `node_not_found`, 409 or 422 without a v3 code, any other status | keep, retry every 5 minutes, log at error level |
| 404 without a v3 body | the route is gone: keep, look at meta again, retry in minutes |
| timeout, reset connection, 408, 429, 5xx | keep, resend the same batch: 2 s, 4 s, 8 s ... capped at 5 minutes, plus or minus 25% jitter, at least `Retry-After` (up to an hour) |

POSTs are never retried automatically by the HTTP client on either API: on v3
it would be safe, but the spool already resends, and an automatic retry would
double how long a report can hang on a panel that does not answer.

### What it cannot save

Traffic counted since the last report (at most one push interval, 60 s) is only
in memory. SIGTERM, a reload and a reboot write it to the spool; `kill -9`, a
kernel panic or a power cut lose it, as on v1/v2.

### Tests

- `common/spool`, `api/v2board`, `node`, `conf`: unit tests for every rule above,
  against a fake panel that can lose answers, cut them off, answer with
  somebody else's page, drop routes or stop.
- `test/e2e/run.sh`: a second mock panel in v3 mode (node 3). Not run in CI
  (needs v2node and xray binaries).
- Against the real panel code (v2board and the overlay, MariaDB, Redis, Horizon)
  with real traffic: `docs/node-api-v3.md` in `relaylinx-panel`, "What was
  proven".
