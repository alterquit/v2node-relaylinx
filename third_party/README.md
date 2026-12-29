# Bundled cores

v2node builds against these two modules through `replace` directives in
`go.mod`. They are plain source trees (no `.git`), exported from the branches
below.

## xray-core

Base: **Xray-core v26.11.9** (tag `v26.11.9`, commit `676eaf66`), the latest
stable release (marked "Latest" on GitHub; later tags on `main` are
unreleased).

Commits on top, in order:

| Commit | What |
|---|---|
| `c6850df8` | Hysteria proxy: fix panic from uint8 fragment-count truncation (upstream #7591, cherry-picked) |
| `b37b94b9` | XHTTP server: reject duplicated GET on an active session to avoid panic (upstream #7579) |
| `e61b24bf` | XDNS finalmask: validate fragmented upload length at server side (upstream #7507) |
| `79de753c` | ActivityTimer: drop stale activity in SetTimeout() (upstream #7519) |
| `a3365884` | Update klauspost/compress to v1.20.4 for CVE-2026-116591 (upstream #7431) |
| `d3a127fe` | v2node protocol additions ported from `wyx2685/xray-core@8b958a12`: AnyTLS and TUIC (proxy + transport), Shadowsocks multi-user lookup cache, sharded replay filter, quieter logs |
| `4fc7844a` | TLS config: publish hot-reloaded certificates atomically (fixes a data race between the certificate reload ticker and TLS handshakes) |

On top, directly in this tree (`proxy/proxy.go`, marked `[v2node]`): **a spliced download is counted while it
runs.** On a VLESS Vision node the kernel copies a download straight to the customer once the site's own TLS 1.3 is
under way. Upstream adds its bytes to the counters when the connection ends; here they are added every 256 KB, at no
measurable cost. Covered by `core/splice_test.go`; carry the marked part over when the core is updated.

Also directly in this tree (`proxy/freedom/freedom.go`, marked `[v2node]`): **AnyTLS and TUIC customers cannot reach
the node's own network either.** Upstream blocks loopback and private addresses by default for a list of protocols,
and these two, which come from the fork, were not on it. The log line of such a refusal, which names the destination,
is at `info` instead of `warning`. Covered by `core/private_test.go` and `core/log_test.go`.

Deliberately **not** carried over from `wyx2685/xray-core`:

- The 63 unreleased upstream `main` commits the fork had merged (breaking
  config changes such as the removal of the nested `vnext`/`servers`
  outbound format, app/reverse and the blackhole outbound). Only the
  server-side crash and security fixes listed above were backported.
- The trojan "first buffer from pool" change: it releases a pooled buffer
  with `defer` after handing its ownership to a `BufferedReader`, so the same
  memory can be reused by another connection while still queued.
- Upstream #7545 (per-account cancellation context). v2node closes a removed
  user's connections itself (`core/app/dispatcher/linkmanager.go`).

The branch history ships as `xray-core-v2node-stable.bundle` (commits on top
of the `v26.11.9` tag). To publish it and depend on it by version instead of
by path:

```bash
git clone https://github.com/XTLS/Xray-core.git xray-core && cd xray-core
git fetch /path/to/xray-core-v2node-stable.bundle v2node-stable:v2node-stable
git remote add mine git@github.com:<you>/xray-core.git
git push mine v2node-stable
# then, in v2node:
go mod edit -replace github.com/xtls/xray-core=github.com/<you>/xray-core@v2node-stable
go mod tidy
```

The same works for `reality-v2node-stable.bundle` against
`https://github.com/XTLS/REALITY.git`.

## reality

Base: `XTLS/REALITY@4bb46b2` (the version Xray-core v26.11.9 pins), which
includes two upstream fixes the `wyx2685/REALITY` fork lacked (bounded probe
handshakes, empty-SNI record detection), plus the fork's single compatibility
patch: allow standalone X25519 key shares (clients that do not send an
X25519MLKEM768 share, e.g. some mihomo versions).

On top, directly in this tree (`tls.go`, marked `[v2node]`): **connections for other sites are refused.**
Upstream passes every connection that does not sign in to the decoy (`dest`), whatever site it asks for. When
the decoy sits on a host shared with other sites, such as Cloudflare, that makes the node an open forwarder to
all of them. Here a connection reaches the decoy only when it asks for one of the node's own server names:

| The visitor sends | Answer |
|---|---|
| TLS with one of the node's names, without a valid sign-in | The decoy's, as upstream |
| TLS with another name or none | The alert `unrecognized_name`, byte for byte what nginx sends with `ssl_reject_handshake on`. The decoy gets nothing |
| A TLS hello that cannot be read | The alert `decode_error`. The decoy gets nothing |
| Not TLS, such as a plain HTTP request | The decoy's answer to the bytes read so far. Nothing sent after them is passed on |

Clients that sign in always send one of the node's names, so nothing changes for them. What stays: whoever asks
for the decoy's name can still use the decoy's site through the node, and on some shared hosts reach a neighbour
by naming it only in the HTTP request. A decoy that is not on a shared host avoids that too.
Covered by `test/reality`. When REALITY is updated, carry the marked parts over and run that test.
