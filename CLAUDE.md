# CLAUDE.md: v2node-relaylinx

Context for AI assistants working on this repository. Read `REWORK.md` first.

## What this is

The Relaylinx node backend: wyx2685/v2node reworked onto stable Xray-core
v26.11.9 (with backported fixes), Go 1.27.5, Docker image
`ghcr.io/alterquit/v2node`. It talks to a wyx2685/v2board panel over the v1/v2
node API, and to the Relaylinx overlay's v3 node API when `/api/v3/meta` lists
`node-v3` (`ApiVersion`: auto, v1 or v3).

## Rules

- Never lose or double count traffic. On v1/v2 a batch is resent only when the
  panel certainly did not apply it: no connection, a refusal below 500, or a
  500/503 with the panel's own JSON error. A timeout, a proxy's 502/504 or an
  error page leaves it open, and then the traffic is dropped: when in doubt lose
  a minute of traffic, never bill a customer twice. The next report waits until
  the panel answers a read, so an outage costs one report. On v3 every batch has an id and stays in the
  disk spool until the panel's answer names that batch. A slice of traffic goes
  either into a v3 batch or into a v1 push, and a v3 batch never goes through
  v1. Never add automatic retries of POSTs.
- Keep the node token out of URLs and logs on v3, and out of error logs on v1/v2.
- Nothing that runs is stopped before the new config has passed `core.Check`, and one node's bad config
  never stops another (REWORK.md, "Reloads"). A panel form accepts anything.
- The panel API is not ours to change: v1/v2 behaviour must stay compatible with
  an unmodified panel.

## Checks

```
go vet ./... && go test -race ./...
```

## Platform documentation (keep it current)

The documentation for the whole platform (panel overlay, portal, apps, nodes)
is the Claude Doc "Relaylinx Next documentation" (private; the link is in the
CLAUDE.md of relaylinx-panel and relaylinx-desktop, never here: this repository
is public).

Every time a feature or fix is merged or released, update it in the same piece
of work: add a row at the top of Release notes (date, part, one line, where),
add it to `CHANGELOG.md`, update every section the change touches (Overview state, Node backend,
Configuration reference, Known limits), and move the date at the top. The same
rule is in relaylinx-panel and relaylinx-desktop.
