---
title: What peer is for, and what it is not for
date: 2026-12-17
tags: [peer, scope, design]
status: agreed with the owner 2026-12-17; Team Lead decides with the owner whether it lands and what changes in docs/p2p-data-plane.md
---

# What peer is for

Peer is like iMessage for the homelab's agents. One host's agent asks
another host's agent for something, they can talk back and forth, they can
send attachments, and the sender sees read receipts. The owner watches and
approves; the owner does not chat.

## What it does

- **Threads.** A request becomes a thread. The target may ask a question
  back, the sender may reply, and everything stays in that thread. The
  agent that started a thread closes it. A maximum age closes it anyway.
- **Who starts a thread.** Any host may start one: devbox, homelab, the
  MacBook and Home Assistant. Home Assistant's tasks stay untrusted: their
  steps wait for the phone, as today.
- **Approval.** The phone approves steps, as today. One tap may approve a
  whole thread: it holds until the thread closes, so a follow-up in the same
  thread does not ask again. Deny lists, the host's policy and the cost and
  time limits still hold under it.
- **The owner.** Reads every thread on the page and approves on the phone.
  The owner does not write in threads.
- **Attachments.** Small files for the job: logs, screenshots, patches,
  config files, a small tarball. Up to 32 MiB a file. Both ways, on every
  host, Home Assistant included.
- **Read receipts.** The sender sees the state: delivered, read, working,
  waiting for the phone, answered. Plus short progress notes from the run.

## What it is not

- **Network and identity.** Tailscale connects the hosts, encrypts and says
  who is who. Peer uses it and builds no network of its own.
- **A shell.** When the owner wants to type commands, that is SSH.
- **Syncing and big copies.** Keeping folders the same on several hosts,
  backups, media and large copies belong to Syncthing, rsync or backup
  tools, not peer.
- **A live view of every step.** No full live output stream between hosts.
  Receipts and progress notes are enough.

## Later, not part of "done"

- **Secrets.** Peer may later pass a secret from one host to another. The
  phone approves each one. The value goes to a protected place on the
  target (the secret store or a 0600 file), never to the agent: the agent
  only learns that the secret is in place. Today peer carries no secrets,
  and that stays true until this has its own design and grilling.

## Done

Peer is done when every host can start a thread, talk back and forth in it,
attach small files both ways, and see receipts, and the owner can watch every
thread on the page and approve on the phone. After that only fixes, except
secrets above.

## Order

Threads first, then attachments, so files belong to a message in a thread
and are not built twice.

## What this changed in docs/p2p-data-plane.md (applied 2026-12-17)

- **Cut phase 4** (live output streamed host to host).
- **Files belong to thread messages**, not only to a request or a result.
- **Home Assistant receives files through the Hemma Agent add-on's own
  Tailscale node, not host networking.** Tested 2026-12-17 (peer requests
  `Ru_aRbEC3eGrBkvwyqP_yw` and `WhVJOUzEZlLgpNfkSD9deg`):
  - The add-on runs `tailscaled --tun=userspace-networking
    --statedir=/data/tailscale` (1.104.7) as root, node `hemma-agent`
    (`100.94.35.9`, `tag:hemma-agent-ssh`). Its LocalAPI socket is the
    default `/var/run/tailscale/tailscaled.sock`, mode `srw-rw-rw-`, and the
    peer listener (root) can use it.
  - A listener on `127.0.0.1:7791` in the container got a connection from
    the MacBook to `100.94.35.9:7791`: the line arrived and the reply went
    back. So in userspace mode, `tailscaled` passes incoming tailnet TCP to
    `localhost`.
  - The listener sees the caller as `127.0.0.1:<port>`, not as the tailnet
    address. `whois` on that full `127.0.0.1:<port>`, while the connection
    is open, names the real caller (`oscars-macbook-pro`). `whois` on the
    bare `127.0.0.1` fails (`peer not found`). So the receiver must pass the
    full remote `ip:port` to WhoIs, and do it before it closes. Then the
    normal WhoIs and capability check works on the box. The plan's weaker
    "no-WhoIs mode" is not needed.
  - The data port binds `127.0.0.1` only, so the LAN never reaches it, and
    the add-on needs no `host_network`, no `ports` and no `--port=0`.
  - Still to do: today the node's packet filter lets in only the owner's
    MacBook, iPhone and desktop, on every port. devbox and homelab cannot
    see it, and neither can the box's own `tag:ha-agent` node. The grants
    need `src` devbox and homelab (and macbook), `dst` `tag:hemma-agent-ssh`,
    `tcp:7791`, with the `deliver` capability. The node is also the add-on's
    SSH node, so the new grant must open only `tcp:7791`.
  - Senders push to `100.94.35.9`, not to the box's `tag:ha-agent` address.
    The hub must learn that data address from the box's listener (the hub
    sees the box as `tag:ha-agent`), for example from a configured value in
    `peer.json`.
  - Not tested: the capability in `CapMap` (no grant gives it to this node
    yet), and how the userspace path performs with 32 MiB.
- **Whole-request approval becomes whole-thread approval.** The signed text
  covers the first message today; what a later message in a granted thread
  shows on the page, and whether its files enter the hash, needs deciding.
- **The plan says Home Assistant "may not send requests"**; whole-request
  approval exists for Home Assistant's requests, and the identity doc's
  example grant gives `homeassistant` only `result` and `status`. Check
  which is true. The owner wants Home Assistant to start threads.
