---
title: One approval may cover a whole peer request
date: 2026-12-17
module: internal/peer, internal/hemma, internal/peerclient
tags: [peer, approval, hemma, security, signing]
status: built on branch t3/whole-request-approval, waiting for the owner's answer
---

# One approval may cover a whole peer request

The owner decided on 2026-12-17 that one tap on the phone may approve a
whole peer request instead of one exact step at a time. This page says what
that tap allows, what still bounds it, why it is safe, the signed text, and
how a mixed fleet moves over. The Hemma side (prompt, phone screen, signing)
is in the last part; Hemma's own `docs/homelab.md` gets the same contract
when it lands.

## Why

A Home Assistant to homelab request parked three times on read-only `git`
and `grep` calls and expired after costing $1.47; even `hostname; uptime`
parked. That is the listener's untrusted-sender rule
(`internal/peerclient/hook.go`, `Park`, step 4): a request whose sender is
`homeassistant` parks on every call outside the allow list, without asking
the classifier, and each park needs a tap on the exact step.

Requests from other hosts do not park like that. Their calls outside the
allow list go to Claude Code's auto-mode classifier under the host's policy
(`docs/headless-claude-run-gate.md`), which lets the request's own steps
through (soft rules yield to an explicit ask) and blocks what the policy
forbids. Their parks are classifier blocks.

## What one tap allows now

The approval screen offers two choices for a step park:

- **Approve this step** (unchanged, the default and the prominent button):
  the one parked call runs once. Every later step is gated as before.
- **Approve the whole request** (new, a second button behind a confirmation):
  the parked call runs once, and for the rest of that request the listener
  drops the untrusted-sender rule. Calls outside the allow list then go to the
  classifier under the host's policy, as a request from any other host does.
  They no longer wait for a tap one by one.

In plain terms: the tap tells the target host "the operator has read this
task and stands behind it; treat it like a task from a trusted host".

The second choice is offered only where it changes something: on a step park
that the untrusted-sender rule caused, reported by a listener that knows the
grant (below). A classifier block is never offered it, so the phone never
promises "later steps will not ask" for a request where they would.

## What still bounds it

- **One request.** The grant is stored on that request's row and handed to
  the listener with each claim of it. It ends when the request ends (done,
  failed, denied, expired or cancelled): the hub hands out no claim of a
  finished request. A retry with a new id is a new row with
  no grant. Nothing on a host remembers a grant between claims.
- **Never another request.** A run of a granted request may not send a
  peer request: the hub refuses a request that carries a granted run's token
  (`granted_request`, 403), whatever form the call took. The hook denies a
  call that plainly sends one (a `peer` command with `send` and then
  `request` in it) up front, so the run hears why. Without the rule, a
  granted Home Assistant task could start a request on another host, where
  it would arrive from the target host and not as Home Assistant's. A park
  on such a call before any grant offers the step only. To let a Home
  Assistant task send a request on, approve its steps one by one.

  What stays outside, as for any run: a run that strips its own run token
  and sends as the host itself, which the classifier judges.
- **Only Home Assistant's requests.** The hub offers the choice only on a
  request whose sender is `homeassistant`, the one sender the untrusted
  rule parks. A run of another host's request that marks its park grantable
  gets the step choice only: no listener rule would lift for it.
- **The deny list is unchanged.** The hook checks the deny list (the host's
  list plus the floor: the approver routes, and the request verbs for a child
  run) before anything else, grant or not, and denies without a park. No
  approval of either kind can run such a call.
- **The policy still judges every step.** Under a grant the hook gives no
  decision for calls outside the allow list, so the classifier runs: its
  `hard_deny` rules (never delete outside the worktree, never touch secrets,
  never enrol approver keys, and the host's own) still block, and a block
  still parks for a tap on that exact step, offered as "this step only". The
  grant never makes the hook answer `allow` for a call it has not seen, which
  is the one answer that would skip the classifier.
- **The allowance is unchanged.** A grant covers tool steps, not money or
  time. A request still starts with 10 USD and 2 h, and a limit park still
  needs its own tap to add the same again, so a granted run that goes wrong
  stops within the allowance.
- **The approver phone.** Enrolling a new phone or revoking the current one
  clears every grant on a request that has not ended. A run already going
  keeps its grant until it ends or parks; cancel the request to stop it then.
- **The text the operator read.** The phone shows the target host, the
  sender and the request's full text, and signs a hash of exactly those
  fields. The choice is offered only when the full text fits on the screen
  uncut (4000 UTF-16 units, Hemma's prompt limit) and every character of it
  shows (`PlainText`): no control, format, private-use or unassigned
  characters (so no bidi controls, zero-width or tag characters), no spaces
  but the plain one and tab, no blank fillers, at most 16 blank characters
  in a row and never two blank lines in a row. The phone applies the same
  rule. The homelab refuses a signature whose hash does not match the
  request it stores.
- **What the phone signs.** The phone signs the approval as it was on
  screen when the operator chose the whole request, and stops reloading
  while the confirmation is open; if a reload shows another text for the
  same approval, it offers the step only.

## The choice on the phone

Both choices are offered; "approve this step" stays the safe default. The
push itself is unchanged: it has no buttons and opens the approval screen
(Hemma ADR 0005), where the step and the request can be read.

When the whole-request choice is offered, the screen shows the full request
text in its own section, and the second button, **Godkänn hela begäran…**,
opens a confirmation that says:

> **Godkänn hela begäran?**
> Ett tryck godkänner det här steget och resten av begäran på `<host>`.
> Senare steg frågar inte igen förrän begäran är klar, misslyckas, avbryts
> eller går ut. Undantag: ett steg som värdens regler stoppar, och när
> begäran når sin gräns för kostnad eller tid. Det som alltid nekas på
> `<host>` nekas fortfarande. Godkännandet gäller bara den här begäran.
> Den får inte skicka nya begäranden till andra värdar, och ett nytt
> försök frågar från början.

(In English: one tap approves this step and the rest of the request on
`<host>`. Later steps will not ask again until the request is done, fails,
is cancelled or expires. Except: a step the host's rules block, and when
the request reaches its cost or time limit. What is always refused on
`<host>` is still refused. The approval covers only this request. It may
not send new requests to other hosts, and a retry asks from the start.)

Neka (deny) is unchanged: it ends the request, and is signed as today.

## Threat model

Trusted: the enrolled phone's Secure Enclave key, the homelab hub, and the
target host's listener and its hook. Not trusted: Home Assistant and the
Hemma hub on it (ADR 0005: it must never be able to approve on its own), the
request's sender, and everything a run reads.

| Threat | Why it fails |
| --- | --- |
| The Hemma hub forges or upgrades a decision (step to request) | It has no key. The scope is in the signed text, whose first line differs (`hemma-approval-v2`), so a step signature never verifies as a whole-request one. |
| The Hemma hub shows the phone a harmless text for a harmful request | The phone hashes the host, sender, id and text it shows, and signs that hash. The homelab hashes the request it stores; a different text gives a different hash and the decision is refused. |
| A whole-request approval is replayed on another request, a later round, or a retry with a new id | It names the request id, the round, the parked step's fingerprint and the content hash, and applies only while that request is parked at that round. A new id is a new row with no grant. |
| A run (say, prompt-injected) forges a park that offers the whole-request choice | It still needs the operator's tap, with the full real text on screen. Once granted, the run has what a trusted host's run has: the deny list and the policy's hard_deny still hold, and the allowance caps cost. |
| A granted run sends a request to another host (where it would not count as Home Assistant's) | The hub refuses a request carrying a granted run's token, and the hook denies a plain send up front. |
| The request text hides part of itself on the phone (bidi controls, zero-width or tag characters, blank runs) | The whole-request choice is offered only for text whose every character shows (`PlainText`), on the homelab and on the phone. |
| The Hemma hub swaps the text while the operator reads | The phone signs the approval as shown when the operator chose, pauses reloading during the confirmation, and offers the step only if the text changed. |
| A run of a trusted host's request marks its park grantable | The hub offers the whole-request choice only on Home Assistant's requests. |
| An old listener ignores the grant | The choice is never offered for its parks: only a listener that understands grants marks a park as grantable. |
| Home Assistant sends a misleading task | The operator reads the full text before choosing the whole request. Steps the policy forbids still park one by one. |
| A lost phone | Revoking it on the page clears every open grant; its signatures are refused from then on. |

What this does not defend against, as today: a host whose own policy is too
loose, and a classifier mistake. Both were already outside the gate for
requests from every other host.

No web or CLI approval path is added. Every approval still needs the
enrolled phone's signature, checked by the homelab against the key it
enrolled itself.

## The signed fields

A step approval and any deny are signed exactly as today (`hemma-approval-v1`,
Hemma's `docs/homelab.md`, "The signed text"), so the per-step path does not
change by a byte.

A whole-request approval signs this text: UTF-8, lines joined by `\n`, no
trailing newline, ECDSA P-256 with SHA-256, DER, unpadded base64url, as v1:

```
hemma-approval-v2
request=<request id>
round=<round, decimal>
step=<fingerprint of the parked step>
scope=request
content=<request content hash>
decision=approve
expires=<the prompt's expires_at, decimal>
```

The content hash is the lowercase hex SHA-256 of this text (same rules; the
text is last and verbatim, so it may hold newlines):

```
hemma-request-v1
request=<request id>
sender=<sender host>
host=<target host>
text=<the request's full text>
```

The phone computes it from the fields it shows, never from a value it was
sent. The homelab computes it from its stored row (`peer.RequestContentHash`).
`expires` bounds when the decision may be applied, as in v1; the grant itself
lasts as long as the request.

New fixtures, checked on every side as the v1 ones are:
`fixtures/approval-signing-v2.{txt,json}` and `fixtures/approval-content-v1.txt`
(the content text, byte for byte) in Hemma, copied to
`internal/hemma/testdata/`. The request text in them holds a newline and
non-ASCII letters, so a side that trims, normalises or re-encodes it fails.
Each side checks:

1. The content text built from the `.json`'s `request`, `sender`, `host` and
   `text` equals `approval-content-v1.txt`, and its SHA-256 is `content`.
2. The signed text built from the `.json` equals `approval-signing-v2.txt`.
3. `signature` verifies over it with `public_key`, and not over the v1 text
   of the same fields.

## The wire

| Where | Field | Rule |
| --- | --- | --- |
| Listener to hub, park | `grantable` (bool) | True when the hook parked under the untrusted-sender rule. Only a listener that honours `granted` sends it. Old hubs ignore it. |
| Hub, request JSON (the claim's answer, and every other view of a request) | `granted` (bool) | Present, `true`, only when the request holds a whole-request approval, so a request without one keeps the old members. Old listeners ignore it. |
| Hub to Hemma, prompt | `scopes` (array) | `["step"]` or `["step","request"]`; absent means `["step"]`. `request` only for a grantable step park of a request without a grant, whose text fits uncut, is valid UTF-8, and whose id, sender and host are 1-64 printable ASCII characters without spaces. Old Hemma hubs drop it. |
| Hemma to the phone, approval | `scopes` | As stored. Old phones ignore it. |
| Phone to Hemma, decision | `scope` | `step` (default) or `request`; `request` only when offered, and only with `approve`. |
| Hemma to hub, decisions poll | `scope` | `step` or `request`; absent means `step`. |

The hub refuses a whole-request decision unless the request is parked at that
round and fingerprint, the park is a grantable step park, the request has no
grant yet, and the content hash matches. It then approves the park (the step
runs once, as today) and records the grant (`granted_round`) in the same
transaction.

The listener sets `PEER_REQUEST_GRANTED=1` in a granted run's environment.
The hook skips the untrusted-sender rule when it is set, and the run's
envelope tells the model that the whole request was approved and that a step
the classifier blocks still waits for the operator.

## The hub's schema

The first additive step, `db/migrations/001_whole_request.sql`, adds two
columns to `peer_requests`:

- `park_grantable BOOLEAN NOT NULL DEFAULT FALSE`: the current park may take
  a whole-request approval. Every park writes it.
- `granted_round INTEGER`: the round whose approval granted the whole
  request; NULL for none. Set by a whole-request approval, cleared on an
  approver change while the request has not ended.

The store applies the steps a database has not had at open and counts them
in `meta` (`schema_steps`). `PRAGMA user_version` stays 2 (the cancel
rebuild, `migrate1to2`): the steps are additive, and sqlc lists columns
explicitly, so a hub binary from `50500df` on runs unchanged on a database
the new one moved forward. That was checked by opening such a database with
`50500df`'s code and sending, claiming, parking and cancelling requests on
it. Rolling the hub back to there needs no restore.

One caveat for a rollback: the old hub does not know grants, so a phone
enrolled or revoked on it clears none. Rolled forward again while such a
request is still open, the request has its grant back. After rolling
forward, cancel open Home Assistant requests if the phone changed in
between.

## Migration and rollout

Every pair of old and new parts keeps working, and an old part anywhere only
means the whole-request choice is not offered:

| Old part | Effect |
| --- | --- |
| Hub | Sends no `scopes`, ignores `grantable`; Hemma and the phone offer the step only. |
| Hemma hub | Drops `scopes`; the phone offers the step only. |
| Phone app | Ignores `scopes`; signs v1 step approvals. |
| Listener | Never marks a park grantable, ignores `granted`; parks stay per step. |

The order:

1. **homelab-peer lands** (hub and CLI in one commit). The hub accepts v1 and
   v2 decisions and offers the choice only for grantable parks, which no
   deployed listener sends yet, so nothing changes on the phone.
2. **The hub is deployed** (`homelab stacks fetch peer`, approve, restart).
3. **Hemma hub lands** (stores `scopes`, takes and checks `scope`, hands it
   out) and ships to Home Assistant on merge.
4. **Hemma app** goes to TestFlight once the owner says so.
5. **Listeners that receive Home Assistant's requests update**: homelab
   (`peer update` as root), and devbox. The Home Assistant listener needs no
   update for this: grants matter on the host that runs the request, and Home
   Assistant does not send requests to itself.

Rolling back any one part returns to per-step approvals; a grant already
recorded is then simply not used by an old listener. The hub rolls back
without a database restore (above). Parks an old hub records leave
`park_grantable` as it was, so after rolling forward again a request the old
hub parked may offer the whole-request choice for that one park; the grant
then still leaves every call to the classifier and the deny list.

## Alternatives rejected

- **The grant makes the hook allow every call except the deny list.** It
  would also cover requests from every host, but a hook `allow` skips the
  classifier, so the policy's hard_deny rules would no longer stop a step the
  operator never saw. A prompt-injected run could delete data or reboot the
  host on the strength of one tap on a harmless-looking task.
- **The hub approves later parks of a granted request by itself.** It works
  with old listeners, but it cannot tell a classifier's hard_deny block from
  an untrusted-sender park, so it has the same hole, and every step costs a
  stop and a resume.
- **Only the new choice on the phone.** The owner prefers both, and the
  per-step approval stays the right answer for a request whose text the
  operator does not want to stand behind in full.

## Related

- `docs/headless-claude-run-gate.md`: the gate this changes, and why a hook
  `allow` beats the classifier.
- `docs/peer-hub-tailnet-identity.md`: who may send requests.
- Hemma `docs/homelab.md` and ADR 0005: the prompt, the phone and the v1 text.
