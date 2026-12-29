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
| Panel returning an empty user list was treated as "no change", so every user stayed active. | 304 and an empty list are distinguished; an empty list removes the users, once the panel has sent it three times in a row: one can come from a panel in the middle of an import. |
| One user the core rejected (or a short SS-2022 key, which panicked) failed the whole add; the rest of the sync was skipped. | Per-user errors; failed users are retried on the next sync. |
| Limiter wrote plain maps (`AliveList`, `UUIDtoUID`) that connection goroutines read concurrently, which can kill the process with "concurrent map read and map write". | Atomic snapshots and copy-on-write entries; covered by a `-race` stress test. |
| An expired dynamic speed limit deleted the user's limit entry, after which all their connections were rejected. | Falls back to the user's base limit. |
| Any task error stopped that periodic task forever (e.g. cert renewal after one failure). | Errors are logged and the schedule continues. |
| A single slow panel response (task timeout) restarted the whole core, dropping every connection. | Reload only after 3 consecutive timeouts. |
| Reload stopped the running core first, then parsed the config; a typo or panel outage took the node down (then `Panic`). | Config and node info are loaded first; on failure the node keeps running. |
| Config watcher watched the file inode, so editors and scripts that replace the file silently ended the watch; it also re-parsed the config racing the main goroutine. | Watches the directory, debounced; SIGHUP also reloads. |
| Log output set to a nil file when it could not be opened. | Keeps the current output. |
| Missing `base_config` panicked; a body that failed to parse was cached as "unchanged" and never retried. | Defaults (60 s, minimum 5 s) and the hash/ETag are only stored after a successful parse. |
| A customer at the device limit was refused on their own device: after it had been quiet for one report window, after every reload or restart of the node, and when another customer behind the same address connected first. The panel's count is up to four minutes old and holds the addresses this node reported itself. | A device's own address no longer counts against it, addresses are kept per customer and across reloads, and after a start of the process the limit waits four minutes, until the panel's count holds nothing from before it. A new device over the limit is refused as before. |
| When a customer's speed limit was lifted, connections that were open kept the old speed until they ended. | They get the new speed at the next sync, like any other change of the limit. |
| When the list of online counts timed out, a change of the user list read just before it was lost for good (the panel answers "unchanged" from then on): a customer who had paid could not connect and one who had expired stayed. A start or reload at that moment ended the process, with the node token in the log. | A slow list of online counts only lifts the device limits until the next poll; the users are taken over whatever happens to it. |
| A reload or a stop did not wait for a sync or a report in progress. When the panel then answered, the sync worked on the core that was gone and the process crashed; a report still being sent was lost if it failed. | Closing a node cancels its sync, lets a report finish (5 s), and only then takes the core away. |
| On a VLESS Vision node (with or without REALITY) a long download was counted only when it ended: an hour of video was in no report until then, and in none if the node was restarted first. When its user was removed or expired, it went on to the end. | Counted every 256 KB while it runs, and the customer's connection is closed when the user is removed. The last bytes of a removed user are reported too. |
| Connections that were open during a reload went on through the old core, where nobody counted them any more: a download of hours was free from the first change of the node's settings on, and removing the user did not end it. | The new core takes over the counters and the open connections. They stay open, are reported, and end when their user is removed. |
| On a stop (SIGTERM, an update) the last report was made up first and the connections ended after it: what customers used while the panel took its time to answer, up to 10 seconds, was lost. | The connections end first, then the last report is made up. |
| A reload stopped the running core and only then asked the panel for the users and built the core from the panel's settings. One 500 at that moment, or a route rule the core refuses (such as a `geosite:` name on a node without that file), ended the process, and it could not start again until the panel was right. | Both happen first. The node keeps running with what it had and tries again at every poll. |
| While the panel's host was off or cut off (no refusal, just silence), the traffic of every minute was given up as "maybe counted", although no connection had been made. Over HTTP/2 the node also kept using the connection from before, for minutes after the panel was back. A maintenance page with status 200 counted as the panel's receipt. | Traffic is kept unless the report went out on a connection; a silent HTTP/2 connection is tried with a ping after 15 seconds and replaced; only an answer in JSON (or an empty one) is a receipt. |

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
- An update no longer takes a working node down. The old script deleted the
  installed version first, so a failed download left a node that could not
  start again. Now the new version is downloaded, checked and tried
  (`v2node version`) beside the old one; only then are they swapped. If the
  new one does not stay up for 15 seconds, the old one and its service file
  come back. A failed update says so and exits with 1. Tested in
  `test/install` (needs root and `unshare`; skipped otherwise).
- `v2node.sh`: no more `wget --no-check-certificate` for a script run as root;
  URLs point at `main` (the repo has no `master` branch).
- Note: Xray v26.11.9's freedom outbound blocks private and loopback
  destinations by default, so users cannot reach the node's local network or
  cloud metadata endpoints. AnyTLS and TUIC nodes were left out of that
  until the core's list got them too (tested for every protocol). Panel `default_out` routes with `finalRules` can
  allow specific ranges.

## Audit records (for the panel's audit log)

For a panel with the Relaylinx overlay and its audit log on. There is no setting on the node: it asks
`/api/v3/meta` when it starts and every five minutes. Only when that lists `node-audit` does it send reports to
`POST /api/v3/node/audit`; any other panel gets nothing, and the node keeps nothing.

- **What the node did**: `node_started` (start or reload, protocol, port), `node_stopped`, `config_changed` (the
  names of the settings, never their values), `reload_failed`, `panel_unreachable` (from the second failed poll,
  with one word why) and `panel_recovered`, `cert_failed`, `records_dropped`.
- **How much each customer used it**, only while the panel's `node_audit.connections` is true: customer id, hour,
  number of connections, bytes up and down. Nothing else: no destination, no domain, no address of the customer,
  no UUID. The types in `api/v2board/audit.go` are the whole of what is sent.

The token goes in a header, never in the URL. A report keeps its id and content until the panel confirms it, and
the panel counts an id once, so nothing is counted twice. Records wait in memory (300 events, 100,000 rows): a
reload keeps them, a normal stop sends them, a crash loses what was not sent yet, about five minutes. Bytes belong
to the hour in which they were reported, so up to one push interval can fall into the next hour.

Customers' destinations are in Xray's access log (`Log.Access`, which stays `none`) and in its own log at `Log.Level`
`debug`: use that for a test, not on a node with customers. At `info`, also the level of a config without one, only
v2node's own lines are written, and Xray's from `warning` up. The audit records never hold a destination.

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

- The panel API sends the node token as a URL query parameter; moving it to a
  header needs a matching panel change (fits the planned `/api/v3`).
- Xray's certificate reload ticker goroutine is never stopped when an inbound
  is removed, so each reload leaves one idle goroutine per certificate.
  Harmless at normal reload rates; an upstream fix would need a lifecycle hook.
- `go mod tidy` could not be run in the build environment; run it once with
  the normal Go proxy and review the go.sum diff.
