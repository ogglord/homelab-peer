# No mixed fleets: every part updates together, and a rollback is a restore

Peer is one owner's homelab, so the hub, every host's listener and CLI, the
Hemma hub and the Hemma app update together. Peer keeps no code for old parts
talking to new ones. Schema steps may rebuild tables, and rolling back means
restoring the database backup. The owner decided this on 2026-12-18, because
the compatibility code (old-hub fallbacks, wire shims, additive-only
migrations, paths for old CLIs, listeners and phones) was adding a branch to
every change, while a mixed fleet only ever lasts the minutes of an update.

## Considered Options

- **Any mix of old and new parts keeps working** (the rule until 2026-12-18:
  `db/embed.go`'s additive-only migrations, the rollout tables in
  `docs/whole-request-approval.md`, `docs/p2p-data-plane.md` and the first
  `docs/threads.md`). Dropped: its cost is paid on every change, and nothing
  in a one-owner homelab needs it.

## Consequences

- Issues #10 (old-hub fallbacks and secret-handover shims) and #11
  (`migrate1to2`) are done by deleting the code.
- A feature that needs the Hemma app (such as `scope=thread`) goes live only
  after the app is on TestFlight. There is no fallback for an old phone.
- Before a schema step that rebuilds a table, back up the hub's database.
