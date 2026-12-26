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

- **One wrong value in a node's form in the panel stopped every node on the server**, again every 10
  seconds until the form was corrected. A new config is now checked before anything is stopped. If the core
  cannot take it, the node keeps its last working config, the other nodes are not touched, and the log says
  why, once. The corrected value is taken over by itself.
- When v2node starts, a node with a wrong config or without an answer from the panel no longer keeps the
  others from starting. It joins by itself once it works. v2node exits only when no node can run.
- **Traffic of connections that stay open across a reload was not counted** from the reload on. It is now, and
  removing a user ends those connections too.
- v1/v2: a 502 or 504 from a proxy, or an error page, no longer counts as "the panel did not get it": it may
  have, and sending the report again billed customers twice. Such a report is dropped, and the next ones wait
  until the panel answers again, so an outage costs one report per node.
- A batch moved back from `dead-letter/` is sent at least once, whatever its age and without a restart.
- An empty `{}` in a node's transport settings, which the panel sends as `[]`, is accepted.
- Two entries for the same node in the config file are refused with a clear message.
- The node token could still show in a log line when it held characters that are escaped in a URL.
- Error pages from a proxy are logged as one short line.

**Going back to v0.5.0**: set `"ApiVersion": "v1"`, restart, and wait until `/etc/v2node/spool/*/pending` is
empty. v0.5.0 does not read that folder.

**Docker**: `/etc/v2node` must be a volume; it holds the reports that are not confirmed yet.

## v0.5.1

**Security: a VLESS + REALITY node no longer forwards strangers to other sites.** Before, every connection that
did not sign in went to the decoy's host, whatever site it asked for. With a decoy on Cloudflare or another
host that many sites share, anybody could use the node as an open forwarder to all of them: it cost traffic the
panel does not count, and lent out the node's address. Now a connection has to ask for one of the node's own
server names; others get the refusal an ordinary nginx sends, and nothing reaches the decoy.

Customers notice nothing: no change in the panel, no new subscription. To check a node, from any computer:

```
openssl s_client -connect <address>:<port> -servername www.cloudflare.com </dev/null
```

It has to say `unrecognized name`, and must not show a certificate.

## v0.5.0

Xray-core v26.11.9 (stable), traffic and reload fixes, hardened secrets and certificates. See
`REWORK.md`, sections 1 to 6.
