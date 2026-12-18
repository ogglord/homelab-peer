---
title: The hub stays the control plane; hosts push data to each other over the tailnet
date: 2026-12-17
module: internal/peer, internal/peerclient, cmd/peer
tags: [peer, tailscale, files, data-plane, design]
status: design agreed with the owner 2026-12-17 and revised the same day to match docs/scope.md; threads designed 2026-12-18 in docs/threads.md; phase 0 built 2026-12-18, phases 1 to 3 built 2026-12-18 ("Phase 1 as built" to "Phase 3 as built"); every phase of this plan is built; open points at the end
---

# The hub stays the control plane; hosts push data to each other

Today every byte between peer hosts goes through the hub, and peer carries
text only: a request's text and a result's body, at most 16 KiB each. This
page plans a hybrid. The hub keeps deciding *who may do what, and when*. The
bytes of files and large results go straight from host to host
over the tailnet. The hub keeps only names, sizes, hashes and summaries.

It builds on whole-request approval (`docs/whole-request-approval.md`) and
changes nothing in it.

## What changed after the scope talk (2026-12-17)

`docs/scope.md` says what peer is for: iMessage for agents. There are
threads, small attachments both ways, and read receipts. The owner watches
and approves. This plan is the attachments part. These changes to the plan
come from that talk:

- **Phase 4 (live output) is cut.** The sender sees read receipts and short
  progress notes, which the hub already carries. Nothing streams output from
  host to host.
- **Threads come first, before phase 1.** A request becomes a thread with
  messages both ways. Files then belong to a *message in a thread*, not only
  to a request or a result. Threads have their own design,
  `docs/threads.md` (2026-12-18). Read "a request with files" below as a
  starter's message in a thread, and "a result with files" as the target's
  message for a turn. Section 3 of `docs/threads.md` lists what that
  changes here.
- **Home Assistant receives files through the Hemma Agent add-on's own
  Tailscale node** (`hemma-agent`, `tag:hemma-agent-ssh`), not through host
  networking. This was tested on 2026-12-17 (section 3). It replaces the
  earlier choice of way a, which is now only the fallback. Phase 3 changes
  accordingly.
- **Home Assistant also sends files with the threads it starts.** It starts
  requests today, and the owner wants that to stay. "Files in requests from
  HA" is no longer left out.
- **Attachments are small and for the job.** The limits in section 5 stand.
  Syncing folders, backups and big copies are not peer's job.
- **Secrets come later, with their own design.** This plan carries no
  secrets.

## The owner's decisions (2026-12-17, before the scope talk)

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
  For the box this first meant host networking for the Hemma Agent add-on.
  That has been replaced by the add-on's own Tailscale node (above;
  section 3).
- **The MacBook sends and receives files too.** It gets a peer listener.
- **The phase order does not matter.**
- **The limits in section 5 stand as proposed.**

## In short

- **The sender pushes, the receiver listens.** A file with a request: the
  sender's listener pushes it to the target's listener. A file in a result:
  the target pushes it to the requester. The host that has the data listens
  for nothing, so nothing can ever read a file from it.
- **One port**, `tcp:7791`, on each receiver's tailnet address only, served by
  the `peer` listener. On the Home Assistant box, the port is on
  `127.0.0.1` in the add-on, and the add-on's own userspace Tailscale node
  passes connections to it. The port accepts a push only from the host the hub
  named, and only for the exact file the hub announced.
- **Identity comes from the tailnet**, as on the hub today. The receiver runs
  WhoIs on each connection and reads the `ogglord.com/cap/peer` capability
  that the tailnet policy gives the caller *towards this host*, with a new
  kind, `deliver`. On the Home Assistant box, peer asks the add-on's own
  `tailscaled` with the full `127.0.0.1:<port>` it sees (section 3). No new
  keys, and no TLS on top of WireGuard.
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
| `homeassistant` | Tailscale add-on in TUN mode (`tag:ha-agent`), and the Hemma Agent add-on's own userspace `tailscaled` 1.104.7 (node `hemma-agent`, `100.94.35.9`, `tag:hemma-agent-ssh`) | **not on the box's address, yes on `hemma-agent`'s** (tested 2026-12-17, section 3) | peer runs in the Hemma Agent add-on, a container without host networking, so connections to the box's own tailnet IP never reach it. Connections to `hemma-agent` do: its `tailscaled` passes them to `127.0.0.1` in the container, and its LocalAPI (`/var/run/tailscale/tailscaled.sock`) answers WhoIs. Outbound goes through the host and is seen as the box (`tag:ha-agent`). |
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
| `PUT /v1/files/<thread id>/<seq>/<sha256>` | a caller with `deliver` whose push the hub announced to this host | the file; `Content-Length` must equal the announced size |

There is nothing else on the port: no reads, no listing, no names in paths, no
directories. A file is addressed by (thread id, message seq, sha256) only
(`docs/threads.md`, section 3).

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

On the Home Assistant box, step 1 asks the Hemma Agent add-on's own
`tailscaled` with the full `127.0.0.1:<port>` the listener sees, while the
connection is open (section 3). Steps 2 to 5 are the same.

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

A whole-request approval (`hemma-approval-v2`) does not change in this plan.
Its content hash covers the request's id, sender, host and text, not its
files. This now matters. The whole-request choice is offered only for requests
from `homeassistant`, and Home Assistant starts requests today and will send
files with them (`docs/scope.md`). **Decided (owner, 2026-12-18,
`docs/threads.md`):** a message's files are shown on the phone, not signed,
and the whole-thread approval's hash (`hemma-thread-v1`) covers the
starter's message texts only. A later message in a granted thread shows on
the page and on the phone's thread screen, with no new tap. So the hub takes
files in Home Assistant's threads once threads ship.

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

### Live output: cut

The earlier phase 4 streamed a run's full output from the target to the
requester's listener. It is cut (owner, 2026-12-17, `docs/scope.md`). The
sender sees read receipts and short progress notes, which the hub carries
today, and nothing else streams between hosts.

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
+  // Peer data plane: a host's peer listener pushes files to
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

Phase 3, the HA box receives files: add the Hemma Agent add-on's own node,
`tag:hemma-agent-ssh`, as a `dst` for the hosts that send it requests. Not
`tag:ha-agent`: connections to the box's own address never reach the add-on
(section 3). The grant opens `tcp:7791` only, because the same node is the
add-on's SSH node.

```diff
-  { "src": ["devbox"], "dst": ["homelab", "macbook"], "ip": ["tcp:7791"],
+  { "src": ["devbox"], "dst": ["homelab", "macbook", "tag:hemma-agent-ssh"], "ip": ["tcp:7791"],
     "app": { "ogglord.com/cap/peer": [ { "host": "devbox", "kinds": ["deliver"] } ] } },
-  { "src": ["homelab"], "dst": ["devbox", "macbook"], "ip": ["tcp:7791"],
+  { "src": ["homelab"], "dst": ["devbox", "macbook", "tag:hemma-agent-ssh"], "ip": ["tcp:7791"],
     "app": { "ogglord.com/cap/peer": [ { "host": "homelab", "kinds": ["deliver"] } ] } },
-  { "src": ["macbook"], "dst": ["devbox", "homelab"], "ip": ["tcp:7791"],
+  { "src": ["macbook"], "dst": ["devbox", "homelab", "tag:hemma-agent-ssh"], "ip": ["tcp:7791"],
     "app": { "ogglord.com/cap/peer": [ { "host": "macbook", "kinds": ["deliver"] } ] } },
```

Notes:

- `tag:ha-agent` is the HA box's own node (the Tailscale add-on). The box's
  pushes leave through it, so it is the `src` in phase 2. `tag:hemma-agent-ssh`
  is the Hemma Agent add-on's own userspace node (`hemma-agent`,
  `100.94.35.9`). It receives, so it is the `dst` in phase 3. Today its packet
  filter lets in only the owner's MacBook, iPhone and desktop, on every port
  (read 2026-12-17). devbox and homelab cannot see it until phase 3's grants.
- The hub's grants, port 7790 and the stack manifest do not change.
- The new kind means nothing to the hub. An old or new hub drops unknown kinds
  (`CallerFromCaps`), and these grants never name the hub anyway.
- If the policy has a broad rule that already opens `tcp:7791` between these
  nodes, devbox, homelab and the MacBook are still safe, because without the
  capability their listeners refuse. The same holds for the HA box, whose
  listener reads the capability through the add-on's own node (section 3).
  The owner's existing rule already lets the MacBook reach every port on
  `hemma-agent`. Without `deliver` towards that node, the box's listener
  refuses it.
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

The box pushes without any change, because its listener can dial out. To
receive, it uses the Hemma Agent add-on's own Tailscale node (owner,
2026-12-17, after the test below). Host networking (way a) is the fallback,
used only if this way fails.

**Connections do not reach the add-on on the box's own address.** The
Tailscale add-on puts the box's tailnet address on the host. The Hemma Agent
add-on is a container on HA's internal bridge, so it never sees connections
to that address.

**The add-on's own node does reach it (tested 2026-12-17).** The Hemma Agent
add-on already runs its own `tailscaled --tun=userspace-networking
--statedir=/data/tailscale` (1.104.7, as root) for its SSH node:
`hemma-agent`, `100.94.35.9`, `tag:hemma-agent-ssh`. In userspace mode,
`tailscaled` passes an incoming tailnet TCP connection to the same port on
`127.0.0.1` in the container. The test (peer requests `Ru_aRbEC3eGrBkvwyqP_yw`
and `WhVJOUzEZlLgpNfkSD9deg`):

- A listener on `127.0.0.1:7791` in the add-on got a connection from the
  MacBook to `100.94.35.9:7791`. The line arrived, and the reply went back.
- The listener saw the caller as `127.0.0.1:41902`, not as its tailnet
  address.
- `tailscale whois --json 127.0.0.1:41902`, run while the connection was
  open, named the real caller (`oscars-macbook-pro`). `whois 127.0.0.1`
  without the port failed (`peer not found`).
- The LocalAPI socket is `/var/run/tailscale/tailscaled.sock` (mode
  `srw-rw-rw-`), and the peer listener runs as root, so it can use it.
- A first test from inside the add-on to its own node's address timed out.
  The node's packet filter does not let in the box's own `tag:ha-agent`
  node, so that test showed nothing about the forwarding.

So on the box:

- **The data port** binds `127.0.0.1:7791` in the add-on, never `0.0.0.0`.
  The LAN never reaches it, and the add-on needs no `host_network`, no
  `ports` and no `--port=0`.
- **WhoIs** asks the add-on's `tailscaled` over its LocalAPI with the full
  `ip:port` the listener sees, before the connection closes. Steps 2 to 5 of
  the receiver's checks (section 1) are then the same as on the other hosts.
  The earlier "no-WhoIs mode" (packet filter plus the sender's address from
  the hub) is not needed.
- **The data address** that senders dial is `hemma-agent`'s (`100.94.35.9`),
  not the box's. The hub sees the box's listener as `tag:ha-agent` at the
  box's address, so it cannot learn this address from its own connection.
  The box's listener reports it in its hello (`data_addr`), read from the
  add-on's own `tailscaled` (owner, 2026-12-18, `docs/threads.md` section 5).
  Nothing is set on the hub. A wrong address does little harm: a
  pusher dials only the address the hub gave, the tailnet guarantees that
  address belongs to one node, and a node that has no announcement for the
  push refuses it.
- **Its own Tailscale node is also its SSH node.** The grant to it must open
  `tcp:7791` only.

| Way | What changes | Cost |
| --- | --- | --- |
| **d. The add-on's own Tailscale node** (chosen) | peer binds `127.0.0.1:7791` in the add-on, uses the add-on's `tailscaled` for WhoIs, and reports `hemma-agent`'s address as its data address. Grants to `tag:hemma-agent-ssh` on `tcp:7791`. | The data plane on the box depends on the add-on's userspace `tailscaled` staying up. Pushes to the box go through userspace networking, which is slower than the kernel (32 MiB not yet measured). |
| a. `host_network: true` for the Hemma Agent add-on (fallback) | The add-on shares the host's network. peer binds the box's tailnet IP. | The ingress status page on 8099 would be on the LAN unless bound to the HA bridge address. The add-on's own `tailscaled` would need `--port=0`. No WhoIs on the box, so it rests on the packet filter and the hub's word on the sender's address. A Hemma repo change to review. |
| b. Publish the port (`ports: 7791/tcp`) | Docker forwards the port into the container. | Open on the LAN too. Worse than a. |
| c. The box does not receive files | Nothing. | The owner wants the box to receive files (`docs/scope.md`). |

**Decided (owner, 2026-12-17):** d, as its own phase (3), after files work
between the other hosts. It needs a `peer` build for the add-on, which binds
loopback and calls WhoIs with `ip:port`, and phase 3's grants. Nothing in the
Hemma Agent add-on's network changes.

## 4. When the hub is down

| Still works | Stops |
| --- | --- |
| A push the hub has already announced and released, with its retries, until it expires | New requests, new files, new announcements and releases, and approvals (Hemma reaches the phone through the hub) |
| A run that is already going (as today) | Discovery: which hosts are up and their data addresses. A host keeps the last ones it was given, but uses them only for transfers already released. |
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

**Changed 2026-12-18 (`docs/adr/0001-no-mixed-fleets.md`):** every part now
updates together, so the "works with old parts" column below is history, and
the phases need no fallbacks. A schema step may rebuild a table.

Each phase ships on its own, and any mix of old and new parts keeps working.
An old part only means the new thing is not offered. The hub decides from
what each listener says in its hello (`data: {"receive": true, "features":
["files"]}`), so it never asks an old host for something it cannot do. The
hub decodes JSON without refusing unknown fields, so an old hub would quietly
drop `files`. The new CLI therefore checks the hub's `features` (in the
identity answer) before it sends a file, and refuses clearly if the hub is
old.

**Changed 2026-12-17 (`docs/scope.md`):** threads come first, before phase 1,
with their own design (`docs/threads.md`, agreed 2026-12-18). Phase 4 (live
output) is cut. Phase 3 now uses the
Hemma Agent add-on's own Tailscale node and is smaller. The owner has also
asked to hold all building until the Ponytail simplification audit of the
code is done.

| Phase | What | Works with old parts because | Effort | Risk |
| --- | --- | --- | --- | --- |
| **Lifecycle module and approval contract (before threads)**, `docs/request-lifecycle.md` | Drop compatibility (#10, #11, the additive rule); one Go transition table and guards own the request lifecycle, with `deadline_at` and after-effects from what changed; the approval contract moves into `hemma`, and a decision is verified and applied in one transaction. No behaviour change except two fixes (a cancel's needless queue push, and the phone's withdraw reason). | No old parts (ADR 0001). | 4-6 days with review | Low-medium: a refactor of the hub's core, pinned by today's tests |
| **Threads**, `docs/threads.md` | A request becomes a thread: messages both ways between the starter and the target, each turn resuming the target's Claude session; `peer reply`, `peer close`; read receipts both ways; at most 7 days, 100 messages, and one 10 USD / 2 h allowance for the whole thread; a deny stops one run, not the thread. One tap (`hemma-approval-v2`, `scope=thread`, content `hemma-thread-v1` over the starter's messages) covers the whole thread, later messages included, until it closes. Also the Hemma hub, the add-on's `peer` and skill, and the Hemma app's approval screen. A table rebuild of `peer_requests` and a new `peer_thread_messages`. Also what a claim authorises (`docs/request-lifecycle.md`, "Left for threads"). | No old parts (ADR 0001): threads go live once every part, the Hemma app included, is updated. | 6-9 days with review (homelab-peer about 5-7, Hemma hub and app about 2) | Medium: session resume over days, and a grant that now covers messages the owner did not read |
| **0. Discovery** | The hub returns each host's tailnet address in the hello answer and stores what each listener says it can do (`receive`, `features`, data port). `peer hosts` and the page show it. `peer doctor` checks that WhoIs works locally and that the data port answers on the tailnet address. No data moves. | New fields only. Old listeners say nothing and count as "cannot receive". | 1-2 days | Low |
| **1. Files with requests** (devbox, homelab, MacBook sending; with threads: files on a starter's messages) | `peer send --file`, the spool, the `peer_files` table (the next numbered step after `db/migrations/001_whole_request.sql`), the `receiving` state, announce and release events, the data port with WhoIs and `deliver`, push with retries, hash check and quarantine, deletion and expiry, and files on the page. Also policy diff part 1 and homelab's firewall. | The hub refuses a send with files to a target that has not said `files`, and names the host to update. An old target never sees files or `receiving`. | 5-7 days | Medium: the first inbound port on the hosts, and it accepts writes |
| **2. Result files** (every target, the HA box included) | `.peer/out/` in the run, `files` in the result, the push to the requester's listener, `peer wait`/`peer show`/`--out`, and the new `peer` in the Hemma Agent add-on. Also policy diff part 2, and the MacBook's listener. | An old requester gets no announcement, so the target keeps the files until expiry and the requester gets the text, as today. | 3-4 days | Low-medium: reuses phase 1's push |
| **3. The HA box receives** (changed 2026-12-17) | peer in the Hemma Agent add-on binds `127.0.0.1:7791`, calls WhoIs on the add-on's own `tailscaled` with the full `ip:port`, and reports `hemma-agent`'s address as its data address. Also policy diff part 3 (`dst` `tag:hemma-agent-ssh`). No network change to the add-on. | Until it ships, the box says it cannot receive, and the hub refuses files to it plainly. | 1-2 days, peer only (a new `peer` build in the add-on) | Low-medium: a new inbound port on the add-on's own node, which is also its SSH node |

Apart from threads first, the order does not matter to the owner
(2026-12-17). Phases 1 and 2 can swap:
files with a request and files in a result use the same push, port, checks
and limits. They differ only in who pushes (the sender of the request, or the
target after its run) and when (before the run, or after it). Whichever comes
first builds the push and its checks, and the other one is then about two
days. Phase 3 needs phase 1, because a file the box receives comes with a
request.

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
- **Live output streamed from host to host** (the earlier phase 4, cut
  2026-12-17). Read receipts and the hub's progress notes take its place.
- **Secrets.** Peer may carry secrets later, with their own design
  (`docs/scope.md`). Nothing in this plan carries one.
- **Host networking for the Hemma Agent add-on**, unless way d fails
  (section 3).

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
- On the HA box: that `CapMap` from the add-on's own `tailscaled` carries
  the `deliver` capability once a grant gives it (no grant does yet; the
  test's WhoIs had an empty `CapMap`), and how fast a 32 MiB push goes
  through userspace networking. That inbound TCP reaches `127.0.0.1` and that
  WhoIs with `ip:port` names the caller were tested on 2026-12-17 (section 3).
- The HA box's RAM size. The design does not depend on it.
- The current tailnet policy itself. Agents cannot read it, so the diffs are
  written against the grants this repo and cloud-infra document.

## Open points for the owner

These came up when the plan was matched to `docs/scope.md` (2026-12-17):

- **Threads.** Decided 2026-12-18: `docs/threads.md`.
- **Home Assistant's files and the signed hash.** Decided 2026-12-18: shown,
  not signed (section 1, `docs/threads.md`).
- **Where the box's data address comes from.** Decided 2026-12-18: the box's
  listener reports it, read from the add-on's own `tailscaled` (section 3).
- **Home Assistant's grant.** `docs/peer-hub-tailnet-identity.md` shows
  `homeassistant` with `result` and `status` only, but Home Assistant starts
  requests today. Check the live grant.

What is left to check is under "Not verified", and is checked while
building.

## Phase 1 as built

Built 2026-12-18. Where it differs from the plan above, or settles what the
plan left open:

- **Who receives.** A listener run with `--claude` and without
  `--data-addr-socket` opens the data port and says `files`. It binds the
  address the hub sees it at (`GET /peer/identity`, `data_addr`), only when
  that is a tailnet IPv4 address, never `0.0.0.0`. The HA add-on does not
  receive (phase 3). Every listener with a spool pushes.
- **Files only on message 1.** `peer send request --file PATH` (repeatable).
  `peer reply --file` is not built: a reply carries text only.
- **The hub refuses** files to itself, to a target whose listener has not
  said `files` (`files_unsupported`), and from a host whose own listener is
  not connected (`no_file_pusher`): the copy would never leave the spool.
- **Where the bytes wait.** The spool is `$XDG_RUNTIME_DIR/peer/spool` (a
  user), `/run/peer/spool` (root), `$TMPDIR/peer/spool` (macOS); the CLI and
  the listener must run as the same user. The quarantine is
  `<state>/files/in/<thread>/<seq>-<sha256>`. The claim moves a turn's files
  to `<run dir>/.peer/in/<thread>/<seq>/<name>`, in the worktree, or in the
  shared run directory on a host without `--checkout`, and adds `/.peer/` to
  the checkout's `info/exclude`. The envelope lists them under "Files".
- **Turn states.** `receiving` until every file is `received`, then
  `waiting` with the turn's deadline kept. A `hash_mismatch` from the
  receiver, or a `missing` or `refused` from the pusher, ends the turn
  `failed: file_failed`; a turn that ends any other way while `receiving`
  sends a drop to both listeners, which delete their copies.
- **Data port answers.** 404 for anything not announced to that caller
  (unknown, another host, another address, expired), 403 without a tailnet
  node or `deliver`, 400 for a wrong length or a cut transfer, 409 when the
  same file is in flight, 503 over the concurrency limits or when WhoIs
  fails, 507 over the quarantine limit, 422 for other bytes than announced
  (deleted at once), 200 once the file is in the quarantine, again too.
- **WhoIs is asked on every push**, not cached. A cache is not needed at 4
  pushes at once.
- **Firewalls.** homelab's `inet homelab_host` input chain accepts all of
  `tailscale0`, and devbox's `INPUT` policy is accept, so neither needed a
  change.

## Phase 2 as built

Built 2026-12-18, on top of phase 1. Where it differs from the plan:

- **Where a run leaves files**: `.peer/out/<thread>/` in its directory
  (the envelope names it), not `.peer/out/`, because hosts without
  `--checkout` share one run directory. The listener empties it when a new
  turn starts (not on a resume after a park) and after it has taken the
  files. It takes plain files only, in name order, while they fit 16 files,
  32 MiB each, 64 MiB in all and the spool; the result's summary names what
  it left and why. The run controls that folder, so the listener follows
  nothing there: no link on the folder's path, no hard link (a file with
  more than one name is not the run's own), each file opened without
  following links and checked to be the one listed. Otherwise a link to the
  home folder would send files the run never read past the gate.
- **Who receives results.** Every listener except the HA add-on's (phase 3)
  opens the data port and says `results` in its hello; one that runs
  requests also says `files`. The hub records a result's files `pending`
  when the starter's listener says `results`, else `failed` at once, and
  tells the target to drop its copies. The text result is delivered either
  way.
- **Where they land**: `$XDG_DATA_HOME/peer/results/<thread>/<seq>/<name>`,
  else `~/.local/share/peer/results/…`, written through `os.Root`. `peer
  wait` (and `send request --wait`, `reply --wait`) waits for the last
  target message's files, prints their paths, and with `--out DIR` copies
  them there; both check each file against its SHA-256 first and read the
  results folder through `os.Root`, as the janitor deletes through it. `peer show` prints the path of each one on this host. A partial
  write is staged in `.part/` of the folder, never beside the file. The
  janitor deletes them after 7 days and an hour. `peer wait` stops waiting
  for a file once its hour is over.
- **Spool names.** A result file is copied before the hub numbers its
  message, so its spool copy is `<thread>/r-<unique>-<sha256>`: each turn's
  copy has its own name, a push reads any copy with the hash and removes
  the one it read (`os.SameFile`), so two turns that send the same bytes
  each keep one. The HA add-on sets `PEER_SPOOL_DIR=/data/peer/spool`, so its copies
  are on disk, not in a container tmpfs; it copies instead of pushing from
  the run's folder.
- **Expiry.** A result file is offered for an hour after the result; the
  thread's end does not drop it (a child thread closes with its result).
- **Not built**: `peer reply --file` (a starter's later messages carry
  text only).

## Phase 3 as built

Built 2026-12-18, as section 3 decided (way d). The add-on's listener
(`--data-addr-socket`) opens the data port on `127.0.0.1:7791`, and only
once its hello has the add-on node's tailnet address to report; without the
add-on's own Tailscale node it receives nothing. WhoIs goes to that node's
`tailscaled` with the full `127.0.0.1:<port>` the listener sees, so the
check that the caller's own address belongs to the node is skipped there;
the announced sender address still must. It takes the lower limits of
section 5: 128 MiB of quarantine under `/data/peer/files/in`, one push in
and one out at a time. Result files land under
`/data/home/.local/share/peer/results` (the add-on's `HOME`). Nothing in
the add-on's network changes; the grants to `tag:hemma-agent-ssh` open
`tcp:7791` only, and should stay TCP-only: WhoIs asks for TCP
(`proto=tcp`), and a push from the node itself is refused. Received
results count against the 128 MiB too. The spool is on disk
(`PEER_SPOOL_DIR=/data/peer/spool`) with the same 256 MiB limit as the
other hosts. WhoIs is not cached (the plan said 30 s).

## Related

- `docs/peer-hub-tailnet-identity.md`: WhoIs and the capability on the hub;
  the hosts now do the same.
- `docs/headless-claude-run-gate.md`: the gate a run's steps go through.
  Received files sit inside the worktree, where the classifier does not ask.
- `docs/whole-request-approval.md`: the v2 signed text this plan leaves as it is.
- cloud-infra `TAILSCALE-MIGRATION.md` (main): the devices, tags and
  addresses used above.
