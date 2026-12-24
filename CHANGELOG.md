# Changelog

## v0.6.0

Traffic reports that cannot be lost or counted twice, on a Relaylinx panel. On any other V2Board
panel nothing changes.

**New: node API v3.** When the panel offers it, v2node moves over by itself:

- Every traffic report is a batch with its own id, written to disk before it is sent and resent with the
  same id until the panel confirms it. The panel counts an id once. A timeout, a panel restart or a
  full week without a panel no longer costs traffic.
- The node token goes in a header, never in a URL.
- If v3 does not work for a node (a firewall, a proxy), it stays on or returns to v1/v2 by itself.

**Settings**, all optional: `ApiVersion` per node (`auto`, `v1`, `v3`), `SpoolDir`, `SpoolMaxMB`. To update
without moving a node to v3, set `"ApiVersion": "v1"` first.

**Fixed**

- The node token could still show in a log line when it held characters that are escaped in a URL.
- Error pages from a proxy are logged as one short line.

**Going back to v0.5.0**: set `"ApiVersion": "v1"`, restart, and wait until `/etc/v2node/spool/*/pending` is
empty. v0.5.0 does not read that folder.

**Docker**: `/etc/v2node` must be a volume; it holds the reports that are not confirmed yet.

## v0.5.0

Xray-core v26.11.9 (stable), traffic and reload fixes, hardened secrets and certificates. See
`REWORK.md`, sections 1 to 6.
