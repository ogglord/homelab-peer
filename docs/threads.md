---
title: Peer threads: a request becomes a conversation
date: 2026-12-18
module: internal/peer, internal/peerclient, internal/hemma, cmd/peer
tags: [peer, threads, approval, hemma, design]
status: agreed with the owner 2026-12-18, revised the same day for docs/adr/0001-no-mixed-fleets.md and docs/request-lifecycle.md; nothing built; building waits for Team Lead
---

# Peer threads

Peer is iMessage for the homelab's agents (`docs/scope.md`). Today a request
goes to one host, one Claude run does it, and one result comes back. A thread
makes this a conversation: the target may ask a question back, the starter
answers, and everything stays in one place until the starter closes it.

This is the first phase of `docs/p2p-data-plane.md`. Files on messages come
after it, in that plan's phases. It builds on whole-request approval
(`docs/whole-request-approval.md`): the same signed text, `hemma-approval-v2`,
gets a new scope, `thread`.

## The owner's decisions (2026-12-18)

1. **Two sides talk**: the agent that started the thread (the starter) and
   the target host. Each new message to the target starts a run there that
   **resumes the same Claude session**, so it remembers the thread. Answers
   to the starter wait until its agent reads them (`peer wait`,
   `peer show`). The starter's host runs nothing new.
2. **Closing**: the starter closes a thread, or the owner cancels it on the
   page. The target cannot close it. **Neka (deny) stops only the current
   run**: the thread stays open, and the starter may try again.
3. **A thread lives at most 7 days** from its start. The allowance, 10 USD
   and 2 h of run time, is **for the whole thread**, not per message. A
   limit park adds the same again, as today.
4. **One tap covers the whole thread**, also the messages the starter sends
   later. Later messages show on the page and on the phone's thread screen,
   with no new push.
5. **Files are shown, not signed.** A message's files (name, size, hash) show
   on the phone, but they are not part of the content hash. Home Assistant
   may then send files.
6. **A deny does not end a whole-thread approval.** It stops that run only.
7. **Read receipts both ways** (section 4).
8. **The Home Assistant box reports its own data address**, read from the
   Hemma Agent add-on's own `tailscaled`. Nothing is set on the hub.
9. **The Hemma app only approves.** It shows a thread on its approval screen
   and nowhere else. The owner reads threads on the hub page.

The owner also accepted these, which I proposed (2026-12-18):

- The phone signs the **starter's messages so far** (their text), not the
  target's answers. The answers show, marked as not signed.
- A run may still start **one** thread on another host, as a run may send a
  request today, and never from a thread approved whole.
- At most 100 messages in a thread, at most 16 KiB of text each.
- Today's requests become threads with one message.

**Revised later on 2026-12-18** (`docs/adr/0001-no-mixed-fleets.md`): there
are no paths for old CLIs, listeners, Hemma hubs or phones. Every part
updates together, and the thread states come by a table rebuild. Threads
build on the lifecycle module in `docs/request-lifecycle.md`, which also
lists what threads must fix: what a claim authorises, and the allowance
across turns.

## 1. What a thread is

A thread has an id, a starter host, a target host, an optional repo, and a
list of messages in order. Each message has a number (`seq`, from 1), a side
(`starter` or `target`), a text, later a list of files, and receipts.

- **Message 1** is what a request is today. `peer send request` starts a
  thread, and the thread's id is the id it prints today. So the hub keeps the
  `peer_requests` row as the thread, and messages go in a new table.
- **A turn** is one run on the target. It starts when the target's listener
  claims the thread with new starter messages in it, and it ends with one
  message from the target: an answer, a question back, or a failure. There is
  no type for "question": the starter reads the text and decides.
- **One turn at a time.** If the starter sends while a run is working, the
  message waits. The next run gets every starter message it has not seen.
- **Who may start.** Any host whose hub grant has `request`: devbox, homelab,
  the MacBook and Home Assistant (`docs/scope.md`). Home Assistant's threads
  stay untrusted: their steps park for the phone, as today.
- **Who may write in it.** The starter, with `peer reply`, and the target,
  through its run's result. The starter is the host, as the hub sees it on
  the tailnet. For a thread a run started, it is that run, by its run token.
  The owner does not write in threads; they read on the page and approve on
  the phone.
- **A thread a run started** closes when that run's turn ends, because
  nothing can reply to it after that. It may not start a thread of its own
  (today's `child_request` rule).

### States

The thread is `open` or `closed`. While it is open, its current turn has
today's request states, so the queue, the claim, parks and the sweep stay as
they are:

| Thread | Turn | Means |
| --- | --- | --- |
| open | `waiting`, `delivered`, `running`, `parked`, `approved` | a starter message is being worked on, as a request is today |
| open | `idle` (new) | the target has answered; the thread waits for the starter |
| closed | `closed` (new), `cancelled`, `expired` | ended by the starter, by the owner on the page, or by the 7 days |

A turn that ends `done` makes the thread `idle`. A turn that ends `failed`
or `denied` adds a message from the target that says so and why, and makes
the thread `idle` too: the thread stays open (decision 2). Only `closed`,
`cancelled` and `expired` end a thread, and only they end a grant.

### Ends and times

| What | Rule |
| --- | --- |
| Maximum age | 7 days from message 1. Then the thread expires, whatever its state: a running run is stopped as by a cancel, and a park is dropped. |
| A starter message nobody picks up | 24 h (today's queue TTL). The turn fails with `expired`, and the thread stays open. |
| A park nobody answers | 24 h, as today. The turn ends `expired`, and the thread stays open. |
| Allowance | 10 USD and 2 h of run time, shared by every turn. When it runs out, the run parks on a limit park; a tap adds 10 USD and 2 h. |
| Size | at most 100 messages, at most 16 KiB of text each. After 100 the hub refuses a reply and says to start a new thread. |

`peer close` and the page's cancel stop a running turn, as `peer cancel`
stops a request today. `peer cancel` stays, as another name for
`peer close`.

### Remembering: the session

The target's listener keeps, for each open thread, the worktree and the
Claude session id of the last run (in its state directory). A new turn runs
`claude --resume <session>` in the same worktree, and its envelope holds only
the new starter messages.

If the session is gone (a reboot, another listener instance, an old
session), the run starts fresh and its envelope holds the whole thread as
text, from the hub. So the session is a speed-up, never the only memory.
When the thread closes, the listener deletes the worktree and forgets the
session.

On the Home Assistant box, worktrees and sessions are under `/data`, as
today.

### The CLI

| Command | What |
| --- | --- |
| `peer send request --target <host> …` | starts a thread, as today. Prints its id. |
| `peer reply <id> [--wait] - <<'EOF'` … `EOF` | adds a starter message. Later: `--file PATH`. |
| `peer wait <id>` | waits for the target's next message, prints it and marks it read. `--return-on-park` as today. |
| `peer show <id>` | the whole thread with receipts, files and the grant. Marks the target's messages read. |
| `peer close <id>` | closes the thread (`peer cancel` does the same). |
| `peer list` | as today, one line per thread, with its turn state and number of messages. |

The skill (`skills/peer/SKILL.md`) tells agents to close a thread when the
job is done, because an open thread keeps a worktree on the target for up to
7 days.

## 2. One tap for the whole thread

Only Home Assistant's threads park step by step (the untrusted-sender rule),
so only they are offered the whole-thread choice, as only they are offered
the whole-request choice today. Everything in
`docs/whole-request-approval.md` stays, with "request" read as "thread",
except what this section says.

### What the tap allows

The step runs once, and for the rest of the thread the listener drops the
untrusted-sender rule. Calls outside the allow list go to the classifier
under the host's policy. That holds for every later turn, also for messages
Home Assistant sends after the tap (decision 4). It ends only when the
thread is closed, cancelled or expires, or when the approver phone changes.
A deny does not end it (decision 6).

What still bounds it, as for a whole request: the deny list, the policy's
`hard_deny` (a block still parks for a tap on that step), the allowance (now
for the whole thread), no new thread from a granted thread (`granted_request`,
403), and a new approver phone clears it.

### What a later message shows

A message the starter sends after the tap starts its turn with no tap. It
shows on the hub page at once, and on the phone's approval screen the next
time that thread parks. It sends no push (decision 4).

One guard I add: in a thread approved whole, the hub refuses a later message
from `homeassistant` whose text is not `PlainText` (the rule in
`docs/whole-request-approval.md`: every character shows). It is not signed,
but the owner may still read it on the page, and it must not hide anything
there. Home Assistant is told to send plain text or start a new thread.

### The signed text

The decision is `hemma-approval-v2` as today, with `scope=thread`:

```
hemma-approval-v2
request=<thread id>
round=<round, decimal>
step=<fingerprint of the parked step>
scope=thread
content=<thread content hash>
decision=approve
expires=<the prompt's expires_at, decimal>
```

The thread content hash is the lowercase hex SHA-256 of this text, with the
same rules as v1 (UTF-8, lines joined by `\n`, no trailing newline):

```
hemma-thread-v1
thread=<thread id>
sender=<starter host>
host=<target host>
message=<seq> <lowercase hex SHA-256 of that message's text>
message=<seq> <…>
```

There is one `message=` line for each starter message that exists when the
thread parks, in order, and none for the target's messages. Each text is
hashed on its own, so the content text has no free text in it and needs no
escaping. The phone hashes each text it shows and builds this text itself; the
homelab builds it from its stored messages (`peer.ThreadContentHash`).

Files are not in it (decision 5). The phone shows each message's file list
(name, size, the first 12 hex digits of the hash) as context, as
`docs/p2p-data-plane.md` already plans for parks.

The hub offers `thread` only on a grantable step park of a thread without a
grant, when all the starter's messages fit on the screen uncut together
(4000 UTF-16 units), every one is `PlainText`, and the id and hosts are
1-64 printable ASCII characters without spaces. Otherwise the phone offers
the step only.

### `scope=request` goes

With threads, every request is a thread, so the hub offers `thread` and no
longer `request`. There is no path for an old phone
(`docs/adr/0001-no-mixed-fleets.md`): threads go live only once the Hemma app
that signs `scope=thread` is on TestFlight.

New fixtures, checked on every side as the v2 ones are:
`fixtures/approval-signing-v2-thread.{txt,json}` and
`fixtures/approval-content-thread-v1.txt` in Hemma, copied to
`internal/hemma/testdata/`. The fixture thread has three starter messages,
one with a newline and non-ASCII letters, and two target messages that must
not change the hash.

### The confirmation on the phone

The button is **Godkänn hela tråden…**, and its confirmation says:

> **Godkänn hela tråden?**
> Ett tryck godkänner det här steget och resten av tråden på `<host>`, också
> meddelanden som `<sender>` skickar senare. Senare steg frågar inte igen
> förrän tråden stängs eller har gått i 7 dagar. Undantag: ett steg som
> värdens regler stoppar, och när tråden når sin gräns för kostnad eller
> tid. Det som alltid nekas på `<host>` nekas fortfarande. Neka stoppar bara
> en körning, inte godkännandet. Tråden får inte starta nya trådar till
> andra värdar.

(In English: one tap approves this step and the rest of the thread on
`<host>`, also messages `<sender>` sends later. Later steps will not ask
again until the thread is closed or 7 days have passed. Except: a step the
host's rules block, and when the thread reaches its cost or time limit. What
is always refused on `<host>` is still refused. Deny stops one run, not the
approval. The thread may not start new threads to other hosts.)

## 3. Files in threads

Files belong to a message (`docs/p2p-data-plane.md`, phases 1 to 3). What
threads change there:

- A file is addressed by (message, sha256): `PUT /v1/files/<thread id>/<seq>/<sha256>`.
- A starter message's files arrive before its turn starts (the `receiving`
  state is a turn state). The run finds them in `.peer/in/<seq>/<name>`, so
  two messages may carry files with the same name.
- A turn's `.peer/out/` files go with the target's message for that turn,
  and the listener empties `.peer/out/` before the next turn.
- Files on a message to the target expire when its turn ends, at most 24 h.
  Files on the target's message expire 1 h after it is posted, as planned.
- **Home Assistant may send files** once threads ship. The hub stops
  refusing them, because the owner decided they are shown, not signed
  (decision 5).

## 4. Read receipts

Each message has receipts, and `peer wait`, `peer show`, `peer list` and the
page show them.

| A message to the target | Means |
| --- | --- |
| sent | the hub stored it |
| delivered | the target's listener got it in a claim |
| read | a run started with it in its envelope |
| working | that run is running; its short progress notes (`peer send status`) show under it |
| waiting for the phone | that run is parked |
| answered | the target posted its next message |
| failed / denied / expired | the turn ended that way; the target's message says why |

| A message to the starter | Means |
| --- | --- |
| sent | the hub stored it |
| read | the starter fetched it (`peer wait` or `peer show` by the starter's host, or the page's API with the starter's identity) |

The owner reading a thread on the page marks nothing read. Receipts are times
on the message (`delivered_at`, `read_at`), and the states come from the
turn, so nothing new streams between hosts. The hub already sends request
events on its stream, and it sends a `message` event when a receipt changes.

## 5. The Home Assistant box's data address

The box's listener asks the Hemma Agent add-on's own `tailscaled` for its
address (LocalAPI `GET /localapi/v0/status`, `Self.TailscaleIPs`, the IPv4
one) and reports it in its hello as `data_addr` (decision 8). The hub stores
it and hands it to senders, and `peer hosts` and the page show it. Other
hosts report nothing, and the hub uses the address it sees on their
connection, as `docs/p2p-data-plane.md` plans.

The hub does not check the address. A wrong one does little harm: a pusher
dials only the address the hub gave it, the tailnet guarantees that address
belongs to one node, and the receiver still checks WhoIs, the pusher's role and the
hub's announcement. If the add-on's node gets a new address, the next hello
carries it.

## 6. What changes in the Hemma app and Hemma Agent

### The Hemma app (TestFlight)

- **The approval screen shows the thread**: the starter's messages in full,
  marked as part of what is approved, the target's messages cut to 500
  characters each and marked as not signed, each message's file list, and
  the step. At most the last 20 messages; the starter's messages are always
  all there when the whole-thread choice is offered.
- **A new button, Godkänn hela tråden…,** with the confirmation above. It
  replaces Godkänn hela begäran….
- **Signing** `hemma-approval-v2` with `scope=thread` and the
  `hemma-thread-v1` content hash, built from what the screen shows. Step
  approvals and denies stay `hemma-approval-v1`, byte for byte.
- **Nothing else.** No thread list, no writing (decision 9). Pushes are
  unchanged.

### Hemma Agent (the Home Assistant add-on)

- **A new `peer` build** with threads: `peer reply`, `peer close`, receipts,
  and session resume when the box is the target. Later it also gets files and
  reports its data address (section 5; data-plane phases 2 and 3).
- **The Hemma hub** in the add-on stores and hands out `scopes: ["thread"]`,
  passes the thread's messages to the phone with the prompt, and takes
  `scope=thread` on a decision.
- **Its agent's skill** learns threads: start one for a job, read the answer
  with `peer wait`, reply to a question in the same thread, and close it when
  the job is done.
- Hemma's `docs/homelab.md` gets the `hemma-thread-v1` contract when it
  lands.

## 7. The wire and the schema

| Where | Field | Rule |
| --- | --- | --- |
| CLI to hub, reply | `POST /v1/threads/<id>/messages` | the starter's text; needs `request` in the caller's grant. |
| CLI to hub, close | `POST /v1/threads/<id>/close` | the starter only, or the owner on the page. |
| Hub, request JSON | `messages`, `turn`, `closed_reason` | new members. |
| Listener to hub, hello | `data_addr` | the box's data address (section 5). |
| Hub to listener, claim | `thread.new_messages`, `thread.history` | the history only when the listener says it has no session for the thread. |
| Hub to Hemma, prompt | `scopes`, `thread` | `["step","thread"]`; `thread` holds the messages the phone shows. |
| Phone to Hemma, Hemma to hub | `scope` | `request` is replaced by `thread`. |

The schema step rebuilds `peer_requests` (back up the database first):
`idle` and `closed` join the state `CHECK` and the transition table
(`docs/request-lifecycle.md`), and the row gets `closed_reason`, `closes_at`
and `granted_scope`. Thread messages go in a new table,
`peer_thread_messages` (thread id, seq, side, text, created, delivered_at,
read_at, turn outcome): the name `peer_messages` is taken by today's status
and result notes. Every existing request gets message 1 from its text and
its result as message 2, and is closed. A rollback is a restore.

## 8. Rollout

Every part updates together (`docs/adr/0001-no-mixed-fleets.md`); there is no
mixed fleet to support.

1. **Before threads**: the lifecycle module and the approval contract
   (`docs/request-lifecycle.md`).
2. **homelab-peer and Hemma land** together: hub, CLI, listener and skill;
   the Hemma hub and the add-on's new `peer`.
3. **The Hemma app** that signs `scope=thread` goes to TestFlight.
4. **Then all at once**: back up the hub's database, deploy the hub, update
   every listener (homelab, devbox, the MacBook, the add-on), and install the
   app.

## Alternatives rejected

- **A fresh run for each message** (no session resume). Simpler, but slower,
  and it pays again to read the whole thread every time. It stays the
  fallback when the session is gone.
- **Runs on both sides** (an answer starts a run on the starter's host).
  More work, more steps to approve, and the starter is usually an agent that
  is already waiting.
- **Deny ends the thread.** The owner wants the starter to be able to try
  again in the same thread.
- **One tap for each new message, or a push for each.** The owner wants one
  tap to cover the thread; later messages still pass the deny list and the
  policy.
- **Files in the signed hash.** The owner chose to show them only. The hub
  still records each file's hash with its message, so a file cannot change
  after it is sent.
- **The data address set on the hub.** It would need updating when the
  add-on's node changes, and a wrong address does little harm.
- **A thread list in the app.** The owner reads threads on the page.

## Not verified

- That `claude --resume` works for a headless run in the same worktree after
  hours or days, with the gate's hooks, and on the HA box under `/data`.
- How large a 7-day thread's session gets, and its cost when resumed.
- Home Assistant's live hub grant: `docs/peer-hub-tailnet-identity.md` shows
  `homeassistant` with `result` and `status` only, but it starts requests
  today, and starting and replying to threads needs `request`.

## Related

- `docs/scope.md`: what peer is for.
- `docs/p2p-data-plane.md`: files on messages, after this phase.
- `docs/whole-request-approval.md`: the grant and `hemma-approval-v2` this
  extends.
- `docs/headless-claude-run-gate.md`: the gate every turn goes through.
