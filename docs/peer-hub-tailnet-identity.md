---
title: Peer hub identity comes from the tailnet, and its rules live outside the repo
date: 2026-10-30
last_updated: 2026-12-18
module: internal/tsnode, internal/peer
tags: [peer, tsnet, tailscale, acl, capability]
---

# Peer hub identity comes from the tailnet, and its rules live outside the repo

Moved from ogglord/homelab (docs/solutions/architecture-patterns) with the
hub, when the hub left homelab-daemon for this stack (#82). Secret handover,
and with it the grants' secret globs, was removed then.

## Context

The hub joins the tailnet as its own tsnet node, `homelab-hub` with
`tag:homelab-hub`, and serves only agent operations on plain HTTP port 7790
of that node. It has no login of its own. Who a caller is, and what it may
do, comes from the tailnet. Half of that contract is the Tailscale ACL, which
this repo does not track, so several traps are invisible from the code.

## Guidance

**Identity and rights.** For every request, `internal/tsnode` runs WhoIs on
the connection's remote address. The host a caller speaks for is its tailnet
machine name (`peerdata.HostName`), and its role comes from the application
capability `ogglord.com/cap/peer` (`internal/peer/identity.go`, `CapName`),
whose entries are `{"role": "trusted"}` or `{"role": "limited"}`. The policy
maps tags and the owner's own user to a role; it never names a host. Entries
with different roles refuse the node, and a node with no entry is refused.
For an untagged node the hub also keeps the user's login, which `peer hosts`
shows beside the role. The body's `sender` field and forwarded-address
headers play no part. A host is enrolled (listed in `peer hosts`) at its
listener's first hello.

| Role | Who | Hub (`tcp:7790`) | Data plane (`tcp:7791`) |
| --- | --- | --- | --- |
| trusted | `tag:trusted` (devbox, homelab, and the router `gl-mt6000`) and every untagged device of `group:me` | everything | pushes request and result files to every peer host |
| limited | `tag:ha-agent` (the Home Assistant box) | everything, but its threads are marked `require_approval`: the target parks every call outside its allow list (the untrusted-sender rule); it sends no files with a request | pushes result files only, and only to trusted hosts |

A receiving listener reads the same capability towards itself
(`peerdata.Resolve`), so the data-plane grants say the pusher's role.

The peer part of the policy (fixed: adding a machine changes nothing here).
Two grants each cover the hub and the data plane:

```jsonc
"groups": {
  "group:me": ["ogglord@github", "ogglord-spare@passkey"]
},
"tagOwners": {
  "tag:trusted":         ["group:me"],
  "tag:homelab-hub":     ["group:me"],
  "tag:ha-agent":        ["group:me"],
  "tag:hemma-agent-ssh": ["group:me"]
},
"grants": [
  { "src": ["tag:trusted", "group:me"],
    "dst": ["tag:homelab-hub", "tag:trusted", "group:me", "tag:hemma-agent-ssh"],
    "ip":  ["tcp:7790", "tcp:7791"],
    "app": { "ogglord.com/cap/peer": [ { "role": "trusted" } ] } },
  { "src": ["tag:ha-agent"],
    "dst": ["tag:homelab-hub", "tag:trusted", "group:me"],
    "ip":  ["tcp:7790", "tcp:7791"],
    "app": { "ogglord.com/cap/peer": [ { "role": "limited" } ] } }
],
"tests": [
  { "src": "tag:ha-agent", "accept": ["tag:homelab-hub:7790", "tag:trusted:7791"],
    "deny": ["tag:trusted:22", "tag:hemma-agent-ssh:7791"] },
  { "src": "tag:trusted", "accept": ["tag:hemma-agent-ssh:7791"], "deny": ["tag:hemma-agent-ssh:22"] }
]
```

An app capability belongs to the node pair, not to a port, so a combined grant
gives the same role towards the hub and towards a host's data port. Any other
grant between the same nodes (the owner's `ip: *` grants) carries no peer
capability and changes nothing here.

- **The machine name is the host.** Peer host names are what the admin
  console shows (`homelab`, `macbook`, `homeassistant`). Rename a machine in
  the admin console; that also stops it renaming itself after its OS
  hostname, which matters because a node that renames itself could take the
  name of a host that has left the tailnet. The hub also pins each host
  name's role the first time a caller speaks for it (`peer_roles`; only a
  trusted caller raises it): a limited node is refused for a name pinned
  trusted, and may not reply on a thread that does not require approval. A
  host that really moves from trusted to limited needs a new machine name.
  A host that is renamed keeps its old row in `peer hosts`; remove it from
  the hub's database.
- A run of a limited host's thread starts child threads that require
  approval too, and a granted run's hook denies `peer reply` as it denies
  `peer send request`.
- **Two tags on the Home Assistant box, not one.** `tag:ha-agent` is on the
  box's own node (the Tailscale add-on): the hub sees the box's listener
  there, and its pushes leave from there. `tag:hemma-agent-ssh` stays on the
  Hemma Agent add-on's own node, which only receives on `tcp:7791` and is its
  SSH node. Merged, the add-on's node would gain the limited role's outbound
  rights and the SSH rules would reach the box's node.
- **`tag:trusted` is a trusted peer host, the router included.** The router
  `gl-mt6000` carries `tag:trusted` and so may start runs on devbox and
  homelab. The owner accepted this: the existing SSH rule from `tag:trusted`
  to `tag:trusted` already gives any such node root SSH on the servers, so
  peer adds nothing a compromised router does not already have.
- An entry without a role (the old per-host `{"host", "kinds"}` grants)
  refuses the node.

**What "every untagged device of the owner is trusted" opens.** Any device
signed in to the tailnet as either of `group:me`'s logins is a trusted peer
host at once, with no policy change: the iPhone, a new laptop, a machine
borrowed for a day, and today the desktop `DESKTOP-KKURSRU`, which runs under
the spare login `ogglord-spare@passkey`. The owner chose to keep both logins
in `group:me`, and heard the risk: whoever holds the spare login has the same
peer rights as the main one, and, since `group:me` owns every tag, can also
put `tag:trusted` or `tag:ha-agent` on a device.
Trusted means its threads run on devbox and homelab under the target's
classifier and policy without the phone approving each step, and that it can
push files to every host. So a stolen or infected device signed in as the
owner can start runs on the servers until it is removed from the tailnet.
Bounds: each target's deny list, hard_deny rules and allowance still hold, and
every file still needs the hub's announcement. Mitigations: keep device
approval on in the tailnet, so a new device does nothing until approved;
keep key expiry on for user devices (tagged ones do not expire); protect the
spare login as well as the main one; remove a lost device at once. A web page
on such a device could reach the hub through it, so the hub refuses any
request with an `Origin` header or a web DNS name as its `Host`
(`fromBrowser`). A plain image or script load sends neither and still reaches
the hub: it cannot read the answer, and the one GET with an effect marks a
message read if the page knows its id. A native app on the device is not
stopped by any of this.

**The tsnet OAuth resolver defaults to ephemeral, unapproved nodes.** At
tailscale.com v1.98.10, `feature/oauthkey` treats a bare `tskey-client-…` as
`ephemeral=true&preauthorized=false`. An ephemeral hub disappears from the
tailnet whenever the hub stops. The hub therefore appends
`?ephemeral=false&preauthorized=true` to the client secret
(`internal/tsnode`). The OAuth client needs only the Auth Keys write scope on
`tag:homelab-hub`. The client ID is never used.

**Clients pin the hub by tailnet IPv4.** homelab runs tailscaled with
`--accept-dns=false`, and the Home Assistant add-on has no MagicDNS, so names
do not resolve. The address (`http://<hub tailnet IPv4>:7790`) is set where
each listener is installed: `peer service install --hub`, which also saves it
in `~/.config/peer/hub` for every later `peer`, and the add-on's
`/data/peer.json` (`"hub"`). `PEER_HUB_URL` overrides both.

The node's keys live in `/var/lib/peer-hub/tsnet` inside the stack, which the
stack's backup folder covers. If that directory is lost, the hub re-enrols as a new node with a
new address: re-pin every client and delete the stale device in the admin
console. A Tailscale Service could give the hub a stable address, but it was
rejected: in HTTP mode a Service hands the hub loopback connections and no
caller identity.

## Why This Matters

A wrong grant or a stale pinned address fails quietly, as a refusal or a
listener that keeps reconnecting, and nothing in the repo shows which side is
wrong. An ephemeral hub looks healthy until the first restart.
