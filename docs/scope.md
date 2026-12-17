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

## What this changes in docs/p2p-data-plane.md (for Team Lead)

- **Cut phase 4** (live output streamed host to host).
- **Files belong to thread messages**, not only to a request or a result.
- **Home Assistant receives files.** First test whether the Hemma Agent
  add-on's own Tailscale node (`tag:hemma-agent-ssh`, userspace) can carry
  the data port: in userspace mode `tailscaled` passes incoming TCP to
  `localhost` in the container, and its LocalAPI would give WhoIs. Not
  tested. Use host networking (the plan's way a) only if that fails.
- **Whole-request approval becomes whole-thread approval.** The signed text
  covers the first message today; what a later message in a granted thread
  shows on the page, and whether its files enter the hash, needs deciding.
- **The plan says Home Assistant "may not send requests"**; whole-request
  approval exists for Home Assistant's requests, and the identity doc's
  example grant gives `homeassistant` only `result` and `status`. Check
  which is true. The owner wants Home Assistant to start threads.
