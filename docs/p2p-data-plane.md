---
title: The hub stays the control plane; hosts push data to each other over the tailnet
date: 2026-12-17
module: internal/peer, internal/peerclient, cmd/peer
tags: [peer, tailscale, files, data-plane, design]
status: design agreed with the owner 2026-12-17, nothing built; no open points
---

# The hub stays the control plane; hosts push data to each other

Today every byte between peer hosts goes through the hub, and peer carries
text only: a request's text and a result's body, at most 16 KiB each. This
page plans a hybrid. The hub keeps deciding *who may do what, and when*. The
bytes of files, large results and live output go straight from host to host
over the tailnet. The hub keeps only names, sizes, hashes and summaries.

It builds on whole-request approval (`docs/whole-request-approval.md`) and
changes nothing in it.

## The owner's decisions (2026-12-17)

- **Push, not pull.** The host that has the bytes sends them. The receiver
  never fetches.
- **Files go both ways.** A request can carry files, and so can a result.
- **No approval for files as such.** A file needs no tap of its own. Its
  name, size and hash are recorded on the hub, and the request's steps are
  gated as today.
- **No endpoint other than peer.** The only thing that listens is the `peer`
  listener itself. Nothing goes through the hub's bytes path, Taildrop,
  `tailscale serve` or any other service.
- **It works on every host, the Home Assistant box included, through peer.**
  For the box this means host networking for the Hemma Agent add-on (owner,
  2026-12-17; section 3).
- **The MacBook sends and receives files too.** It gets a peer listener.
- **The phase order does not matter.**
- **The limits in section 5 stand as proposed.**

## In short

- **The sender pushes, the receiver listens.** A file with a request: the
  sender's listener pushes it to the target's listener. A file in a result:
  the target pushes it to the requester. Live output: the target streams it
  to the requester. The host that has the data listens for nothing, so
  nothing can ever read a file from it.
- **One port**, `tcp:7791`, on each receiver's tailnet address only, served by
  the `peer` listener. It accepts a push only from the host the hub named, and
  only for the exact file the hub announced.
- **Identity comes from the tailnet**, as on the hub today. The receiver runs
  WhoIs on each connection and reads the `ogglord.com/cap/peer` capability
  that the tailnet policy gives the caller *towards this host*, with a new
  kind, `deliver`. On the Home Assistant box, where peer cannot reach WhoIs,
  the tailnet's own packet filter and the sender's address from the hub do
  that job (section 3). No new keys, and no TLS on top of WireGuard.
- **A file is bound to its request by its SHA-256.** The sender hashes its own
  copy once. The hub records name, size and hash with the request and
  announces exactly that to the receiver. The receiver accepts only those
  bytes.
- **The hub down:** nothing new moves. Pushes the hub has already announced
  still finish, and their reports wait in the outbox.

## What the hosts can and cannot do (read 2026-12-17)

| Host | Tailscale | Can listen on its tailnet IP | Notes |
| --- | --- | --- | --- |
| `devbox` (Hetzner) | `tailscaled` 1.106.4, kernel TUN | yes | the listener runs as `ogge`; unprivileged `tailscale whois --json` works and returns `CapMap` (checked); `/run/user/1000` is a 1.6 GiB tmpfs; 15 GiB RAM |
| `homelab` (`node804`, NixOS) | `tailscaled`, kernel TUN | yes, once the NixOS firewall opens `tcp:7791` on `tailscale0` | the listener runs as root |
| MacBook | Tailscale app | yes, while awake: it gets a listener (owner, 2026-12-17); the macOS firewall may ask about it | sleeps; no tmpfs |
| `homeassistant` | Tailscale add-on in TUN mode | **not today**: needs a change to the Hemma Agent add-on (section 3) | peer runs in the Hemma Agent add-on, a container without host networking, so connections to the box's tailnet IP never reach it. It cannot reach the Tailscale add-on's LocalAPI for WhoIs. Outbound works and is seen as the box (`tag:ha-agent`). |
| `homelab-hub` | tsnet | (not a data host) | unchanged |

Today no listener accepts a single inbound connection: every listener only
dials the hub. This plan makes peer listen on the network for the first time,
and what it accepts are writes. That is the main new risk. The design keeps it
small: one port, the tailnet address only, and only writes the hub announced
for that exact sender, size and hash. The data lands in a quarantine folder
whose names the receiver chooses.

## 1. The wire protocol

### Who connects to whom

| Data | Pusher (dials) | Receiver (listens) |
| --- | --- | --- |
| File with a request | sender's listener | target's listener |
| File in a result | target's listener | requester's listener |
| Live output of a run (phase 4) | target's listener | requester's listener, which `peer wait` reads |

Every host that receives needs a running listener; every host that sends files
needs one too, because the listener owns the spool and does the push. A host
without a listener can still send and receive text as today.

### The data port

Each listener opens `http://<its tailnet IPv4>:7791`, plain HTTP/1.1 like the
hub's port 7790. WireGuard already encrypts the path and proves the source
address. It binds the tailnet address only, never `0.0.0.0`, so the LAN never
sees it. The listener learns that address from the hub. The hub already sees
each listener's tailnet address on its connection and returns it in the hello
answer (`data_addr`).

| Method and path | Who may call | What |
| --- | --- | --- |
| `PUT /v1/files/<request id>/<sha256>` | a caller with `deliver` whose push the hub announced to this host | the file; `Content-Length` must equal the announced size |
| `POST /v1/runs/<request id>/output` (phase 4) | a caller with `deliver` that is the request's target, announced by the hub | the run's output as a long body of NDJSON lines |

There is nothing else on the port: no reads, no listing, no names in paths, no
directories. A file is addressed by (request id, sha256) only.

### How the receiver checks the pusher

On every connection the receiving listener:

1. **WhoIs.** Asks the local `tailscaled` who `RemoteAddr` is. On Linux this
   is a plain HTTP call to the LocalAPI unix socket
   (`/run/tailscale/tailscaled.sock` or `/var/run/...`,
   `GET /localapi/v0/whois?addr=…`). On macOS it is `tailscale whois --json`.
   The `peer` binary must not link `tailscale.com`
   (`internal/peerclient/client.go`), and neither way needs it. The answer is
   cached per address for 30 s. An unknown node is refused.
2. **Capability.** Reads `CapMap["ogglord.com/cap/peer"]` from the answer.
   These entries come from grants whose `dst` is *this* host and whose `src`
   is the caller, so a host trusts only what the policy gives the caller
   towards it. The entries are combined exactly as the hub combines them
   (`peer.CallerFromCaps`, moved to a small package both sides can use): one
   host name and its kinds. No entry, or no `deliver`, means `403`.
3. **Announcement.** Looks up (request id, sha256) in its own table of
   expected pushes. Only the hub fills that table, over the listener's
   existing authenticated event stream: "host `<sender>` at `<address>` will
   push `<sha256>`, `<size>` bytes, named `<name>`, for request `<id>`, until
   `<time>`". The caller's host and address must be the announced ones, and
   the push must not be expired, cancelled or already received. Anything else
   gets `404`, so a caller cannot learn what is expected.
4. **Body.** Writes to a new file in the quarantine folder under a name the
   receiver makes up, never the sender's name. It hashes while writing, cuts
   the connection at one byte over the announced size, and accepts only an
   exact size and hash. A wrong hash deletes the file and reports
   `hash_mismatch` to the hub.
5. **Limits.** Per-sender and total concurrency, and the quarantine's total
   size, are checked before the first byte is written.

On the Home Assistant box, steps 1 and 2 are replaced (section 3).

The pusher checks the receiver too. It dials only the address the hub gave it
for that host, and the tailnet guarantees that address belongs to that node.
It pushes only what the hub released to it, and only to that host.

The hub is the only party that allows a transfer. Hosts never allow each
other anything on their own, which is why WhoIs is a second lock and not the
only one. A node with the capability but no announcement from the hub can
write nothing.

### A request with files

1. `peer send --file PATH` (repeatable) copies each file into the sender's
   spool (section 5) with mode 0400, and hashes the copy. Later changes to
   `PATH` do not matter. Then it sends the request with
   `files: [{"name", "size", "sha256"}]`. Names are 1-128 bytes of UTF-8
   without `/`, control characters or newlines, and unique in the request.
2. The hub checks that the target's listener has said it receives files, and
   refuses the send plainly if it has not. Then it stores the list in a
   `peer_files` table: request id, direction, from host, to host, name, size,
   sha256, state and times. It never stores the bytes. The request starts in
   a new queued state, `receiving`, with the normal 24 h queue TTL.
3. The hub announces the files to the target's listener and releases them to
   the sender's listener ("push these to `<target data address>`"). The sender
   pushes at once, retrying with backoff while the target is away, until the
   files expire.
4. The target checks each hash and reports `received`. When every file is in,
   the hub moves the request to `waiting` and delivers it as today. The
   listener claims it, moves the files from quarantine into the worktree under
   `.peer/in/<name>` (kept out of git by `.git/info/exclude`) and starts the
   run. The run's envelope lists them with their sizes and hashes.
5. The hub tells the sender the transfer is done, and the sender deletes its
   copy.

No tap is needed for the files (owner, 2026-12-17). Once they are in, the run
is gated exactly as today: the allow list, the classifier under the host's
policy, and parks for the steps the policy blocks. The hub page and the phone's
approval screen show a parked request's file list (name, size, first 12 hex
digits of the hash) as context. It is not part of any signed text.

A whole-request approval (`hemma-approval-v2`) does not change. Its content
hash covers the request's id, sender, host and text, not its files. Today
that never matters: the whole-request choice is offered only for requests from
`homeassistant`, which may not send requests at all. If the box is ever
allowed to send requests with files, decide then whether the files go into
that hash.

### A result with files

A run writes files to `.peer/out/` in its worktree. When it ends, the target's
listener takes at most 16 of them, copies them into its spool and hashes them
(on the HA box it hashes them where they are, section 5), and posts the result
with a `files` list. The hub records them, announces them to the requester's
listener and releases them to the target, which pushes. The requester's
listener puts them in `~/.local/share/peer/results/<request id>/`, and
`peer wait` and `peer show` print their paths (`peer wait --out DIR` copies
them there). No tap is needed for these either.

If the requester has no listener, the hub says so when the result arrives. The
text result is delivered, and the files are marked `not delivered: <host> has
no listener`. The target deletes them at expiry.

A result's files carry the same trust as its text. A run that reads a secret
could already put it in its 16 KiB of text; files only make that channel
larger. What stops it is the policy's `hard_deny` against touching secrets, as
today.

### Live output (phase 4)

When a run starts, the hub announces the run's output to the requester's
listener and tells the target where to send it. The target opens one long
`POST /v1/runs/<request id>/output` and writes NDJSON lines: tool calls, short
text and progress. The requester's listener appends them to
`$XDG_RUNTIME_DIR/peer/runs/<request id>.out`, a file capped at 4 MiB that keeps
the newest lines, and a local `peer wait` tails that file. If the connection
drops, the target reconnects and sends lines from its own 4 MiB buffer,
numbered so nothing is shown twice. The hub keeps only the state changes and
progress notes it keeps today, and a requester without a listener still sees
those.

## 2. The access-rule changes

All of these are additions; nothing that exists changes. There is one grant
per source host, because an app capability's value is the same for every
source in a grant, and its `host` must name the source. Only the pairs that
move data get a grant, and only one kind exists: `deliver`.

Do not use `tag:trusted` in these grants, because the router `gl-mt6000`
carries it too. Use hosts aliases. `homelab` exists already. `devbox` and
`macbook` are new aliases (`100.103.115.104` and `100.116.143.26` on
2026-12-17). `macbook` must match the host name in the MacBook's existing hub
grant.

Phase 1, files with requests between devbox, homelab and the MacBook (the
MacBook sends here; it starts receiving in phase 2):

```diff
 "hosts": {
   "homelab": "100.94.108.110",
+  "devbox":  "100.103.115.104",
+  "macbook": "100.116.143.26",
 },
 "grants": [
   // … the existing hub grants (dst tag:homelab-hub, tcp:7790) unchanged …
+
+  // Peer data plane: a host's peer listener pushes files and output to
+  // another host's peer listener on tcp:7791.
+  { "src": ["devbox"], "dst": ["homelab"], "ip": ["tcp:7791"],
+    "app": { "ogglord.com/cap/peer": [ { "host": "devbox", "kinds": ["deliver"] } ] } },
+  { "src": ["homelab"], "dst": ["devbox"], "ip": ["tcp:7791"],
+    "app": { "ogglord.com/cap/peer": [ { "host": "homelab", "kinds": ["deliver"] } ] } },
+  { "src": ["macbook"], "dst": ["devbox", "homelab"], "ip": ["tcp:7791"],
+    "app": { "ogglord.com/cap/peer": [ { "host": "macbook", "kinds": ["deliver"] } ] } },
 ]
```

Phase 2, files in results: the targets push to the requesters, so the MacBook
becomes a receiver and the HA box pushes.

```diff
-  { "src": ["devbox"], "dst": ["homelab"], "ip": ["tcp:7791"],
+  { "src": ["devbox"], "dst": ["homelab", "macbook"], "ip": ["tcp:7791"],
     "app": { "ogglord.com/cap/peer": [ { "host": "devbox", "kinds": ["deliver"] } ] } },
-  { "src": ["homelab"], "dst": ["devbox"], "ip": ["tcp:7791"],
+  { "src": ["homelab"], "dst": ["devbox", "macbook"], "ip": ["tcp:7791"],
     "app": { "ogglord.com/cap/peer": [ { "host": "homelab", "kinds": ["deliver"] } ] } },
+  { "src": ["tag:ha-agent"], "dst": ["devbox", "homelab", "macbook"], "ip": ["tcp:7791"],
+    "app": { "ogglord.com/cap/peer": [ { "host": "homeassistant", "kinds": ["deliver"] } ] } },
```

Phase 3, the HA box receives files: add it as a `dst` for the hosts that send
it requests.

```diff
-  { "src": ["devbox"], "dst": ["homelab", "macbook"], "ip": ["tcp:7791"],
+  { "src": ["devbox"], "dst": ["homelab", "macbook", "tag:ha-agent"], "ip": ["tcp:7791"],
     "app": { "ogglord.com/cap/peer": [ { "host": "devbox", "kinds": ["deliver"] } ] } },
-  { "src": ["homelab"], "dst": ["devbox", "macbook"], "ip": ["tcp:7791"],
+  { "src": ["homelab"], "dst": ["devbox", "macbook", "tag:ha-agent"], "ip": ["tcp:7791"],
     "app": { "ogglord.com/cap/peer": [ { "host": "homelab", "kinds": ["deliver"] } ] } },
-  { "src": ["macbook"], "dst": ["devbox", "homelab"], "ip": ["tcp:7791"],
+  { "src": ["macbook"], "dst": ["devbox", "homelab", "tag:ha-agent"], "ip": ["tcp:7791"],
     "app": { "ogglord.com/cap/peer": [ { "host": "macbook", "kinds": ["deliver"] } ] } },
```

Phase 4 (live output) needs no change, because pushing output is `deliver`.

Notes:

- `tag:ha-agent` is on the HA box only; the `hemma-agent` SSH node has
  `tag:hemma-agent-ssh`, and nothing here reaches it.
- The hub's grants, port 7790 and the stack manifest do not change.
- The new kind means nothing to the hub. An old or new hub drops unknown kinds
  (`CallerFromCaps`), and these grants never name the hub anyway.
- If the policy has a broad rule that already opens `tcp:7791` between these
  nodes, devbox, homelab and the MacBook are still safe, because without the
  capability their listeners refuse. The HA box cannot read the capability
  (section 3), so there the grant's `src` and `ip` are what protect it. Such a
  broad rule would weaken that, and should not cover `tag:ha-agent`.
- Host firewalls: NixOS on `homelab` needs
  `networking.firewall.interfaces.tailscale0.allowedTCPPorts = [ 7791 ]`
  unless `tailscale0` is a trusted interface. Check devbox's nftables too.

## 3. Hosts that cannot accept connections

With push, it is the receiver that must listen.

### The MacBook

It sends and receives files through peer like devbox and homelab (owner,
2026-12-17). It gets a listener, a launchd agent from `peer service install`.
Without `--claude` the listener receives result files and pushes the files the
MacBook sends. With `--claude` it also runs requests, and then receives the
files that come with them (add `macbook` to the `dst` of the phase 1 grants).
When it is asleep:

- As a sender, its spool survives sleep, and it pushes when it wakes, within
  the 24 h expiry. Meanwhile the request stays `receiving`, and the hub page
  shows "waiting for macbook to send". A reboot empties the spool, and the
  request fails and says why.
- As a receiver of results, the target retries with backoff for 1 h, then
  gives up. The text result is on the hub either way.

### The Home Assistant box: making it receive through peer

The box pushes without any change, because its listener can dial out. Receiving
needs two problems solved inside peer and its add-on. The owner chose way a,
host networking for the Hemma Agent add-on (2026-12-17).

**Issue 1: connections do not reach the add-on.** The Tailscale add-on puts
the box's tailnet address on the host. The Hemma Agent add-on is a container
on HA's internal bridge, so it never sees connections to that address.

| Way | What changes | Security cost |
| --- | --- | --- |
| **a. `host_network: true` for the Hemma Agent add-on** (chosen) | The add-on shares the host's network. peer binds `<tailnet IP>:7791` only. | Anything else the add-on listens on is then on the box's LAN address too. Today that is the ingress status page on 8099: it must bind to the HA bridge address only, or the LAN can read it. The add-on's own userspace `tailscaled` (the SSH node) must stop using UDP 41641, which the Tailscale add-on holds on the host, so it needs `--port=0`. The add-on already has the `manager` role, so host networking adds little power, but it is a real change to review in the Hemma repo. |
| b. Publish the port (`ports: 7791/tcp`) | Docker forwards the port into the container. | HA publishes on every host address, so the port is open on the LAN too. peer would have to refuse every source outside `100.64.0.0/10`. This is worse than a. |
| c. The box does not receive files | Nothing. | None. Requests to the box stay text only. |

**Issue 2: no WhoIs on the box.** The Tailscale add-on's LocalAPI is inside
that add-on, where Hemma Agent cannot reach it, and peer cannot run its own
`tailscaled` as the box's node. So the box's listener cannot read the caller's
capability. In its place:

- **The tailnet packet filter.** The box's own `tailscaled`, in the Tailscale
  add-on, drops every packet to `tcp:7791` from a source no grant allows. Phase
  3's grants allow only the three senders, so the filter enforces the grant's
  `src` and port, though not its `deliver` kind or `host` name.
- **The hub's word on the sender's address.** The announcement names the
  sender's tailnet address, which the hub learned from its own WhoIs of that
  sender. The box accepts a connection only from that address, and only for
  that announced (request, sha256, size).
- **Binding to `tailscale0`'s address.** On WireGuard a source address cannot
  be faked. Someone on the LAN could send packets to the 100.x address with a
  forged source, but the replies go out over the tailnet, so a TCP connection
  cannot be completed blind.

What it costs: the capability check on the box rests on the hub and the
packet filter, not on a local reading of the grant. A broad grant that opens
`tag:ha-agent:7791` to more sources would let them try to connect, though they
would still need the hub's announcement. The hub is already trusted with every
approval, so this adds little, but it is weaker than on the other hosts.

**Decided (owner, 2026-12-17):** a, with the checks of issue 2, as its own
phase (3), after files work between the other hosts. The Hemma Agent change
(`host_network: true`, the status page bound to the HA bridge address, the SSH
node's `tailscaled --port=0`) lands in the Hemma repo together with the `peer`
build that has the no-WhoIs mode.

## 4. When the hub is down

| Still works | Stops |
| --- | --- |
| A push the hub has already announced and released, with its retries, until it expires | New requests, new files, new announcements and releases, and approvals (Hemma reaches the phone through the hub) |
| A run that is already going (as today), and its live output to a requester's listener that is already connected | Discovery: which hosts are up and their data addresses. A host keeps the last ones it was given, but uses them only for transfers already released. |
| Deleting held and quarantined files at expiry (local timers) | The hub page and history |
| Reports of received files and of results: they wait in the listener's outbox (`internal/peerclient/outbox.go`) and go when the hub is back | Starting a run whose files arrived while the hub was down. It starts once the hub has the `received` reports and delivers the request. |

This is on purpose: without the hub nothing new is allowed. Two hosts never
decide on their own that data may move.

## 5. Limits

Agreed with the owner (2026-12-17). They live in the listener's config, so a host can lower
them.

| Limit | devbox, homelab | MacBook | Home Assistant |
| --- | --- | --- | --- |
| Spool (files waiting to be pushed) | tmpfs: `$XDG_RUNTIME_DIR/peer/spool` (user), `/run/peer/spool` (root) | `$TMPDIR/peer/spool`: on disk with mode 0700, because macOS has no tmpfs | none: result files stay in the run's worktree on disk (`/data`) and are pushed straight from there |
| Quarantine (received, not yet used) | disk, 512 MiB | disk, 512 MiB | disk under `/data`, 128 MiB |
| One file | 32 MiB | 32 MiB | 32 MiB |
| Files per request or result | 16, at most 64 MiB together | same | same |
| All held files on the host | 256 MiB | 256 MiB | n/a (disk) |
| Pushes received at once | 4, at most 2 per sender | 2 | 1 |
| Pushes sent at once | 2 | 2 | 1 |
| Request files expire | when the request ends, at most 24 h (the queue TTL) | same | same |
| Result files expire | 1 h after the result is posted | same | same |
| Stalled transfer | cut after 30 s without a byte, or below 256 KiB/s on average | same | same |
| Live output buffer (phase 4) | 4 MiB per run, on both sides | same | same |

A held file is deleted when the receiver reports it received, when the hub
says the transfer is cancelled, or when it expires. With the hub away, the
receiver's `200` after a matching hash counts as received. A quarantined file
is deleted when its request ends. The spool's total is checked before a copy is
made, and `peer send` refuses with the numbers when a file would not fit.

**RAM on the HA box.** The box receives files to disk (quarantine under
`/data`, then the worktree) and pushes result files that are already on disk.
It hashes a result file where it is, and hashes it again while pushing; if the
two hashes differ it stops. So peer puts nothing in RAM there beyond a few
64 KiB copy buffers and one transfer each way at a time, and the add-on needs
no `tmpfs`. If a container ever did use a tmpfs spool, only peer's own
accounting would limit it: a container tmpfs has no size limit by default, and
its pages count as the add-on's memory and cannot be dropped, only swapped.
That is the reason to keep the HA box on disk.

On devbox and homelab, 256 MiB of tmpfs is a small part of RAM (devbox has
15 GiB, and its runtime dir caps at 1.6 GiB). The listener also refuses a new
spool copy when `MemAvailable` would fall below 1 GiB.

## 6. Rollout

Each phase ships on its own, and any mix of old and new parts keeps working.
An old part only means the new thing is not offered. The hub decides from
what each listener says in its hello (`data: {"receive": true, "features":
["files"]}`), so it never asks an old host for something it cannot do. The
hub decodes JSON without refusing unknown fields, so an old hub would quietly
drop `files`. The new CLI therefore checks the hub's `features` (in the
identity answer) before it sends a file, and refuses clearly if the hub is
old.

| Phase | What | Works with old parts because | Effort | Risk |
| --- | --- | --- | --- | --- |
| **0. Discovery** | The hub returns each host's tailnet address in the hello answer and stores what each listener says it can do (`receive`, `features`, data port). `peer hosts` and the page show it. `peer doctor` checks that WhoIs works locally and that the data port answers on the tailnet address. No data moves. | New fields only. Old listeners say nothing and count as "cannot receive". | 1-2 days | Low |
| **1. Files with requests** (devbox, homelab, MacBook sending) | `peer send --file`, the spool, the `peer_files` table (the next numbered step after `db/migrations/001_whole_request.sql`), the `receiving` state, announce and release events, the data port with WhoIs and `deliver`, push with retries, hash check and quarantine, deletion and expiry, and files on the page. Also policy diff part 1 and homelab's firewall. | The hub refuses a send with files to a target that has not said `files`, and names the host to update. An old target never sees files or `receiving`. | 5-7 days | Medium: the first inbound port on the hosts, and it accepts writes |
| **2. Result files** (every target, the HA box included) | `.peer/out/` in the run, `files` in the result, the push to the requester's listener, `peer wait`/`peer show`/`--out`, and the new `peer` in the Hemma Agent add-on. Also policy diff part 2, and the MacBook's listener. | An old requester gets no announcement, so the target keeps the files until expiry and the requester gets the text, as today. | 3-4 days | Low-medium: reuses phase 1's push |
| **3. The HA box receives** | Hemma Agent: `host_network`, the status page bound to the bridge address, the SSH node's `--port=0`. peer: the no-WhoIs mode (packet filter, sender address from the hub). Also policy diff part 3. | Until it ships, the box says it cannot receive, and the hub refuses files to it plainly. | 2-4 days, two repos | Medium: the add-on's network changes |
| **4. Live output** | The target streams output to the requester's listener, and `peer wait` tails it. The hub keeps state changes and progress notes only. | It falls back to the hub's status notes for an old requester or one without a listener. | 4-5 days | Low |

The order does not matter to the owner (2026-12-17). Phases 1 and 2 can swap:
files with a request and files in a result use the same push, port, checks
and limits. They differ only in who pushes (the sender of the request, or the
target after its run) and when (before the run, or after it). Whichever comes
first builds the push and its checks, and the other one is then about two
days. Phase 3 needs phase 1, because a file the box receives comes with a
request. Live output can come at any point after phase 0.

Effort is rough: working days of one agent with review. It leaves out the
owner's console and phone steps.

## 7. What I would leave out

- **Any other path for the bytes**: a relay through the hub, Taildrop,
  `tailscale serve`, a fetch or read endpoint. Only peer's listener receives,
  and only by push (owner, 2026-12-17).
- **An approval step for files** (owner, 2026-12-17). The hashes on the hub
  are the record.
- **Hosts checking the phone's signature themselves.** The hub is the control
  plane and is already trusted with approvals.
- **New keys, TLS or mTLS on the data port.** WireGuard already encrypts and
  proves who the source is, and WhoIs reads that.
- **Resuming half-done transfers, compression, folders.** 32 MiB over the
  tailnet takes seconds; send a tarball if you need a folder.
- **Files in status messages, files sent to several hosts at once, and one
  held copy shared between requests.**
- **A host-to-host queue for when the hub is down.**
- **Files in requests from HA**, and with them the question of the
  whole-request content hash, until HA is allowed to send requests at all.

## Not verified

- That a grant's `dst` may be a hosts alias for app capabilities. Existing
  grants use aliases only in `src`. If not, use the `100.x` addresses.
- `tailscale whois --json` on the MacBook's Tailscale app, and whether its
  `CapMap` carries app capabilities as on Linux. This was checked on devbox
  only (1.106.4, unprivileged, `CapMap` present).
- That the firewalls on the NixOS host and devbox let `tcp:7791` in on
  `tailscale0`.
- How the macOS firewall treats a `peer` binary from the Nix store, whose path
  changes on every update.
- On the HA box: that `host_network` lets the add-on bind the tailnet address
  the Tailscale add-on created, that the ingress page still works when bound
  to the bridge address, and that HA OS does not filter `tcp:7791` on
  `tailscale0`.
- The HA box's RAM size. The design does not depend on it.
- The current tailnet policy itself. Agents cannot read it, so the diffs are
  written against the grants this repo and cloud-infra document.

## Open points for the owner

None. Everything was decided on 2026-12-17 (the list at the top). What is
left to check is under "Not verified", and is checked while building.

## Related

- `docs/peer-hub-tailnet-identity.md`: WhoIs and the capability on the hub;
  the hosts now do the same.
- `docs/headless-claude-run-gate.md`: the gate a run's steps go through.
  Received files sit inside the worktree, where the classifier does not ask.
- `docs/whole-request-approval.md`: the v2 signed text this plan leaves as it is.
- cloud-infra `TAILSCALE-MIGRATION.md` (main): the devices, tags and
  addresses used above.
