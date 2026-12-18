---
title: One module owns a request's lifecycle, and one contract owns an approval
date: 2026-12-18
module: internal/peer, internal/store, db, internal/hemma, internal/hemma/approvals
tags: [peer, architecture, lifecycle, approval, refactor, design]
status: agreed with the owner 2026-12-18 in an architecture review; nothing built; three steps, each lands alone
---

# One module owns a request's lifecycle

An architecture review on 2026-12-18 looked at where threads
(`docs/threads.md`) will change the code. The hub's request lifecycle came
out first: one transition is spread over five places, and threads rewrite
the state machine. The approval path came out third, and the owner chose to
do it in the same work. This page is the plan. It changes no behaviour
except the two marked below. Threads come after it.

The words are those in `GLOSSARY.md`.

## Why

**A transition has no locality.** To move a request from one state to
another, the code goes through:

1. a `Service` method that checks the input and runs the after-effects
   (`internal/peer/request.go`);
2. a `dbStore` transaction that reads, checks, writes and maps refusals
   (`internal/peer/dbstore.go:214-552`);
3. the from-states as literals in each SQL `WHERE`
   (`db/queries/peer.sql:98-205`);
4. the schema's state `CHECK` (`db/schema.sql:75,101`);
5. the sweep, which reads one clock and branches by state
   (`internal/peer/lease.go:129-161`).

The set of ended states alone is written six times. `dbStore` holds domain
rules (a busy host means requeue, a park that only reports usage, every
refusal of a decision) next to about 20 one-query pass-throughs. The
after-effects are picked from the transition's guard, not from what happened:
cancelling a waiting request pushes the host's queue, because the cancel's
from-list includes `running` (`request.go:790`). One column, `expires_at`,
is the queue, park and run deadline and also the "not ended" marker for
grants.

**An approval is spread over four packages.** The scope is defined twice
(`hemma/signing.go:46-51`, `peer/grant.go:21-32`), the 4000-unit text bound
twice (`hemma/approvals/prompter.go:18`, `peer/grant.go:36`), and the phone's
key is parsed twice (`peer/approver.go:152-172`). The poller verifies a
whole-request signature against content it reads outside any transaction
(`hemma/approvals/poller.go:188`), and `DecideRequest` recomputes the hash
inside one. A replay is caught in two places: the round's compare-and-set,
and an "applied" list the poller writes after the transaction
(`metaApplied`). `scope=thread` would add a branch to about nine production
files.

## The owner's decisions (2026-12-18)

- **Before threads**, as its own work.
- **No mixed fleets** (`docs/adr/0001-no-mixed-fleets.md`). Every part
  updates together, schema steps may rebuild tables, and a rollback is a
  restore. Issues #10 and #11 are done by deleting code.
- **One Go transition table is the only source of from-states.** Every
  compare-and-set query takes them as a parameter, as `FinishPeerRequest`
  already does (`sqlc.slice`).
- **Every transition has one shape**: read the row in the transaction, a Go
  guard from the table decides, then one compare-and-set write. `dbStore`
  keeps only SQL.
- **The schema keeps its state `CHECK`**, and a test fails if it differs from
  the Go list.
- **`expires_at` becomes `deadline_at`**, with one meaning: the current
  state's deadline. "Ended" is read from the state.
- **After-effects come from what changed**: the transition reports from,
  to and reason, and one place maps that to effects.
- **The module stays inside package `peer`.** Its interface is today's
  `Service` methods.
- **Tests stay fast and light**: through the `Service`, on in-memory SQLite,
  with a fake clock, no sleeps and no HTTP. `internal/peer` stays under 1 s.
- **The approval contract moves into package `hemma`**, and `peer` verifies
  and applies a decision in one transaction.
- **One replay guard**: the row remembers the last applied decision.
- **What a claim authorises** (the stale `step_hash`, below) is fixed inside
  threads, not here.

## Step 1: drop compatibility

- Issue #10: the old-hub fallbacks in the CLI and client (`peer list`'s host
  filter, `cancel`'s not_found fallback, `RequestDetail`'s fallback in
  `internal/peerclient/client.go:405-423`) and the removed secret-handover
  wire shims (`Secrets`, `SecretNames`, `Value` in `internal/peer/wire.go`).
- Issue #11: `migrate1to2`.
- `db/embed.go`: the "every step is additive" rule goes. A step may rebuild a
  table. Its comment says to back up the database first.

## Step 2: the lifecycle module

### The transition table

One table in `internal/peer/lifecycle.go` lists every transition:

| Transition | From | To | Guard (Go) |
| --- | --- | --- | --- |
| send | (new) | waiting | sender may send; a run's request has no parent and no grant |
| deliver | waiting, approved | delivered | attempt matches |
| requeue | delivered | waiting, or approved after a round | delivered before the cut-off |
| claim | waiting, delivered, approved | running | attempt matches; no other running request on the host, else requeue |
| park | running | parked | attempt, instance, token match; a usage-only report updates usage and stays running |
| result | running | done, failed | attempt and instance match |
| lose | running | failed | the lease, a silent host, or the run deadline |
| approve | parked | approved | round and fingerprint match; the decision verifies (step 3) |
| deny | parked | denied | as approve |
| cancel | waiting, delivered, running, parked, approved | cancelled | the sender asks |
| expire | waiting, delivered, parked, approved | expired | the deadline has passed |

The rows above are today's transitions (the table in the header comment of
`request.go`, which this replaces). The `Terminal()` set, the
`PrunePeerRequests` filter, `Cancel`'s from-list and the `queryState` filter
all read the table.

### One shape for every transition

Each transition runs in one transaction:

1. **Read** the row.
2. **Guard**: the Go function for that row of the table decides, from the
   row and the input, whether the transition happens, and if not, which
   refusal. The rules now in `dbStore` move here: busy means requeue
   (`dbstore.go:257-260`), the usage-only park (`276-288`), the decision
   refusals (`489-511`).
3. **Write**: one compare-and-set query whose `WHERE` takes the from-states
   from the table and the guard's columns (attempt, instance, token, round).
   A race the read did not see still loses here.
4. **Report** what changed: from-state, to-state, reason.

`dbStore` keeps the SQL and the row mapping, and nothing else. It is not a
port: there is one adapter, real SQLite, and the tests use it too (the
earlier audit removed the one-adapter `Store` interface on purpose, #6).

### After-effects from what changed

One function maps a report to its effects:

| What changed | Effects |
| --- | --- |
| left `running` | wake waiters, push the host's queue |
| entered `parked` | prompt the phone |
| left `parked` | withdraw the prompt, **with the reason** (approved, denied, cancelled, expired, approver changed) |
| entered an ended state | write the result message (in the transaction, as today), wake waiters |
| anything else | wake waiters |

**Two behaviour changes**, both fixes:

- Cancelling a request that was not running no longer pushes the host's
  queue.
- `Prompter.Withdraw` gets the reason, so the phone no longer says "the
  request expired" on a cancel or a phone change
  (`hemma/approvals/prompter.go:24,78`).

### The clock

`expires_at` is renamed `deadline_at` in a table rebuild. It has one meaning:
when the current state passes by itself. The transition that enters a state
sets it, as today: 24 h for waiting, parked and approved; delivered and the
requeue keep it; running gets the remaining time allowance plus `RunGrace`.
Grants read "not ended" from the state, not from the deadline
(`ClearPeerRequestGrants`, `peer.sql:204-205`). Threads add a second
column, `closes_at`, for the 7 days.

### The state `CHECK`

`db/schema.sql` keeps its `CHECK (state IN (…))` as the database's last
guard. A test reads the schema and fails if its list differs from the Go
states. Changing the states is a table rebuild.

## Step 3: the approval contract

### Package `hemma` owns the contract

Into `internal/hemma`:

- the scopes (`step`, `request`; `thread` comes with threads);
- the signed texts (`hemma-approval-v1`, `-v2`) and the content texts and
  hashes (`hemma-request-v1`, moved from `peer.RequestContentText` and
  `RequestContentHash`);
- verify, and the key's decoding and id;
- the text bound (4000 UTF-16 units) and `PlainText`'s rule, used by the
  offer and by the prompter.

`peer` imports `hemma` (no cycle: `hemma` imports nothing of peer's) and
drops `peer.Scope`, its content hash, `MaxGrantText` and
`checkApproverKey`'s own decoding. `hemma/approvals` keeps the long poll,
the prompts and the state reports, and passes decisions through.

### Verify and apply in one transaction

`peer` takes the signed decision as Hemma delivers it: request, round,
fingerprint, scope, approve or deny, expiry, key id and signature. Inside
the decide transaction it:

1. reads the request and the enrolled approver;
2. builds the signed text, and for a wider scope the content hash from the
   row it is about to change;
3. verifies the signature with the enrolled key;
4. runs the approve or deny transition (step 2), and records or clears the
   grant.

`Service.RequestContent` and `Decision.Content` leave the interface. The
`approvals.Hub` interface shrinks to the approver and the decision.

### One replay guard

The row remembers the last decision applied to it (round, fingerprint,
scope, approve or deny). A decision that matches it reports "applied"
again, so a decision Hemma sends twice after a failed report is not shown
as refused. Any other decision on a round that has moved on is refused, as
today. The poller's `metaApplied` list and its meta key go.

## Tests

The suite stays fast and light (owner, 2026-12-18). `internal/peer` runs in
0.76 s today, through the `Service` on real SQLite, and stays under 1 s:
`make check` fails above it.

- Lifecycle tests go through the `Service` methods, on in-memory SQLite,
  with a fake clock. No sleeps, no HTTP (`http_test.go` keeps testing the
  HTTP mapping only).
- A test helper reaches any state only through real transitions. The
  raw-SQL state forgeries go: `request_test.go:447,477,481,566` (approved
  rows with `approval_cycles=0`, which real transitions never make), the
  forged `expires_at` in `TestSweepExpiresOnlyDueRequests`, and the forged
  sender in `grant_test.go:100-104`.
- One table-driven test walks every row of the transition table, including
  a refused from-state for each.
- A test checks the schema's `CHECK` against the Go states.
- Approval: one fixture test in `hemma` replaces the pair
  `peer/grant_test.go TestRequestContentFixture` and
  `hemma/signing_test.go TestFixtureV2`. The `fakeHub` in
  `approvals_test.go:61-101` and most of `TestRefusedDecisions` and
  `TestWholeRequestApprovalRefusals` become `peer` tests that hand in signed
  decisions. The duplicated "text too long" and "park not grantable" cases
  go. The poll, cursor and backoff tests stay.

## Left for threads

- **What a claim authorises.** `frameOut` sends the last park's `step_hash`
  in every state (`wire.go:302`), and the listener pre-approves any
  `step_hash` it gets (`peerclient/runner.go:472`). Today one request is one
  run, so it only repeats an approved step on an approved re-run. Under
  threads, turn 2 would pre-approve turn 1's step. Threads must store what a
  claim authorises as one fact and clear it when used.
- **The thread states** (`idle`, `closed`), by a table rebuild, as rows in
  the transition table.
- **The allowance across turns.** The hub keeps `MAX(spent_usd)` of Claude's
  cumulative session cost (`peer.sql:142,150`). A turn that starts a fresh
  session restarts that at 0, so the hub would undercount.

## Not verified

- That every compare-and-set query can take its from-states through
  `sqlc.slice` with sqlc's SQLite engine, as `FinishPeerRequest` does.
- The suite time after the change.
- That Hemma's decision carries everything step 3 needs (key id, signature,
  scope, expiry) without a change on the Hemma side. The poller reads all of
  them today.

## Related

- `docs/adr/0001-no-mixed-fleets.md`: why there is no compatibility code.
- `docs/threads.md`: the next change, which this prepares.
- `docs/whole-request-approval.md`: the grant and the signed texts.
- `GLOSSARY.md`: the words.
