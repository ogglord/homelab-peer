-- Compare-and-replace of the host's listener instance. Instance ids are
-- opaque; "newer" means a start time (unix ms) at or after the stored one, so
-- the current instance can re-hello and a superseded instance is refused.
-- Returns 0 rows when refused.
-- name: PeerHello :execrows
INSERT INTO peer_hosts (name, instance, instance_started_at, last_seen_at) VALUES (?, ?, ?, ?)
ON CONFLICT (name) DO UPDATE SET
    instance = excluded.instance, instance_started_at = excluded.instance_started_at,
    last_seen_at = excluded.last_seen_at
WHERE excluded.instance_started_at >= peer_hosts.instance_started_at;

-- name: GetPeerHost :one
SELECT * FROM peer_hosts WHERE name = ?;

-- The acknowledged sequence only moves forward.
-- name: AdvancePeerAckedSeq :exec
UPDATE peer_hosts SET acked_seq = MAX(acked_seq, CAST(sqlc.arg(seq) AS INTEGER)) WHERE name = sqlc.arg(name);

-- name: InsertPeerMessage :one
INSERT INTO peer_messages (id, kind, request_id, sender, target, phase, body, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING seq;

-- Status and results for a host after its cursor, in sequence order.
-- name: ReplayPeerMessages :many
SELECT * FROM peer_messages
WHERE target = sqlc.arg(target) AND seq > sqlc.arg(after) AND kind IN ('status', 'result')
ORDER BY seq LIMIT sqlc.arg(limit);

-- name: GetPeerMessageOutcome :one
SELECT * FROM peer_message_outcomes WHERE sender = ? AND id = ?;

-- name: InsertPeerMessageOutcome :exec
INSERT INTO peer_message_outcomes (sender, id, kind, target, request_id, outcome, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- Messages past retention that belong to no request row: standalone status,
-- and every message of a request already pruned. A message of a request that still
-- exists goes with that request.
-- name: PrunePeerMessages :execrows
DELETE FROM peer_messages
WHERE peer_messages.created_at < sqlc.arg(cutoff)
  AND (peer_messages.request_id IS NULL OR peer_messages.request_id NOT IN (SELECT r.id FROM peer_requests r));

-- name: PrunePeerOutcomes :execrows
DELETE FROM peer_message_outcomes WHERE created_at < ?;

-- name: GetPeerMessage :one
SELECT * FROM peer_messages WHERE sender = ? AND id = ?;

-- Unread status and results addressed to a host, oldest first.
-- name: ListPeerInbox :many
SELECT * FROM peer_messages WHERE target = ? AND NOT read ORDER BY seq LIMIT ?;

-- name: MarkPeerMessageRead :exec
UPDATE peer_messages SET read = TRUE WHERE seq = ?;

-- name: MarkPeerRequestResultRead :exec
UPDATE peer_messages SET read = TRUE
WHERE request_id = sqlc.arg(request_id) AND target = sqlc.arg(target) AND kind = 'result' AND NOT read;

-- name: ListPeerMessagesForRequest :many
SELECT * FROM peer_messages WHERE request_id = ? ORDER BY seq;

-- name: ListPeerMessagesForRequestAfter :many
SELECT * FROM peer_messages WHERE request_id = sqlc.arg(request_id) AND seq > sqlc.arg(after) ORDER BY seq;

-- Everything a host acknowledged has been delivered.
-- name: MarkPeerMessagesDelivered :exec
UPDATE peer_messages SET delivered = TRUE
WHERE target = sqlc.arg(target) AND seq <= sqlc.arg(seq) AND NOT delivered;

-- name: ListPeerHosts :many
SELECT * FROM peer_hosts ORDER BY name;

-- name: ListRecentPeerMessages :many
SELECT * FROM peer_messages ORDER BY seq DESC LIMIT ?;

-- name: ListRecentPeerOutcomes :many
SELECT * FROM peer_message_outcomes ORDER BY created_at DESC, sender, id LIMIT ?;

-- Requests (threads). Every UPDATE below is one compare-and-set taking its
-- from-states as a JSON array (from internal/peer/lifecycle.go; sqlc.slice
-- mis-numbers parameters after it). ClosePeerThread and EndPeerTurn (for
-- child threads) are the only statements that write an ended state.

-- A request (thread) as sent (waiting, or receiving while its files arrive).
-- name: InsertPeerRequest :exec
INSERT INTO peer_requests (id, sender, target, text, repo, state, deadline_at, closes_at, parent_id, require_approval, created_at, updated_at)
VALUES (sqlc.arg(id), sqlc.arg(sender), sqlc.arg(target), sqlc.arg(text), sqlc.narg(repo), sqlc.arg(state),
        sqlc.arg(deadline_at), sqlc.arg(closes_at), sqlc.narg(parent_id), sqlc.arg(require_approval), sqlc.arg(created_at), sqlc.arg(updated_at));

-- name: GetPeerRequest :one
SELECT * FROM peer_requests WHERE id = ?;

-- name: GetPeerRequestByToken :one
SELECT * FROM peer_requests WHERE run_token_hash = ?;

-- Requests a host's listener should be pushed, in arrival order.
-- name: ListPushablePeerRequests :many
SELECT * FROM peer_requests
WHERE target = sqlc.arg(target) AND state IN (SELECT value FROM json_each(sqlc.arg(from_states)))
ORDER BY created_at, id;

-- waiting|approved -> delivered, after a push. Keeps deadline_at: waiting and
-- delivered share one 24 h window, so a request bouncing between them never
-- outlives it.
-- name: MarkPeerRequestDelivered :execrows
UPDATE peer_requests SET state = 'delivered', delivered_at = sqlc.arg(now), updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND attempt = sqlc.arg(attempt)
  AND state IN (SELECT value FROM json_each(sqlc.arg(from_states)));

-- delivered -> waiting (or approved, when an approved step or limit
-- authorization is waiting to be claimed), for one host or all, when the
-- push was not claimed: the host said hello again, was busy, its run ended,
-- or the claim timed out. Keeps deadline_at.
-- name: RequeuePeerRequests :many
UPDATE peer_requests
SET state = CASE WHEN authorized_step_hash IS NOT NULL OR authorized_limit THEN 'approved' ELSE 'waiting' END,
    updated_at = sqlc.arg(now)
WHERE state IN (SELECT value FROM json_each(sqlc.arg(from_states)))
  AND delivered_at <= sqlc.arg(delivered_before)
  AND (target = sqlc.narg(target) OR sqlc.narg(target) IS NULL)
RETURNING target;

-- waiting|delivered|approved -> running at the pushed attempt, unless the
-- host already has a running request (one run per host). Consumes the
-- per-claim authorization (authorized_step_hash, authorized_limit) and
-- resets session_spent_usd when the listener starts a fresh session.
-- name: ClaimPeerRequest :execrows
UPDATE peer_requests
SET state = 'running', attempt = attempt + 1, instance = sqlc.arg(instance), run_token_hash = sqlc.arg(token_hash),
    claimed_at = sqlc.arg(now), deadline_at = sqlc.arg(deadline_at), updated_at = sqlc.arg(now),
    authorized_step_hash = NULL, authorized_limit = FALSE,
    session_spent_usd = CASE WHEN CAST(sqlc.arg(has_session) AS BOOLEAN) THEN session_spent_usd ELSE 0 END
WHERE peer_requests.id = sqlc.arg(id) AND peer_requests.target = sqlc.arg(target)
  AND peer_requests.attempt = sqlc.arg(attempt)
  AND peer_requests.state IN (SELECT value FROM json_each(sqlc.arg(from_states)))
  AND NOT EXISTS (SELECT 1 FROM peer_requests r WHERE r.target = sqlc.arg(target) AND r.state = 'running');

-- running -> parked at the run's attempt, instance and token: a new round,
-- not prompted yet. Cost is tracked against the current session's high-water
-- mark so retries are idempotent and fresh sessions add onto total spent_usd.
-- name: ParkPeerRequest :execrows
UPDATE peer_requests
SET state = 'parked', approval_cycles = approval_cycles + 1, park_kind = sqlc.arg(park_kind),
    tool = sqlc.narg(tool), step = sqlc.narg(step), step_hash = sqlc.narg(step_hash),
    fingerprint = sqlc.narg(fingerprint), park_reason = sqlc.narg(park_reason),
    park_grantable = sqlc.arg(park_grantable), parked_seq = sqlc.arg(parked_seq),
    spent_usd = spent_usd + MAX(0.0, CAST(sqlc.arg(spent_usd) AS REAL) - session_spent_usd),
    session_spent_usd = MAX(session_spent_usd, CAST(sqlc.arg(spent_usd) AS REAL)),
    used_seconds = used_seconds + sqlc.arg(used_seconds),
    deadline_at = sqlc.arg(deadline_at), updated_at = sqlc.arg(now), notified_at = NULL, prompt_id = NULL
WHERE id = sqlc.arg(id) AND state IN (SELECT value FROM json_each(sqlc.arg(from_states)))
  AND attempt = sqlc.arg(attempt) AND instance = sqlc.arg(instance)
  AND run_token_hash = sqlc.arg(token_hash);

-- A run's result (or late listener park report) adds its cost delta and time.
-- name: AddPeerRequestUsage :exec
UPDATE peer_requests
SET spent_usd = spent_usd + MAX(0.0, CAST(sqlc.arg(spent_usd) AS REAL) - session_spent_usd),
    session_spent_usd = MAX(session_spent_usd, CAST(sqlc.arg(spent_usd) AS REAL)),
    used_seconds = used_seconds + sqlc.arg(used_seconds)
WHERE id = sqlc.arg(id);

-- End the current turn of an open thread: moves to idle (no pending starter
-- messages), waiting (follow-up starter message arrived while running; next
-- turn starts immediately), or closed (child thread auto-closes).
-- name: EndPeerTurn :execrows
UPDATE peer_requests
SET state = sqlc.arg(to_state),
    turn = CASE WHEN sqlc.arg(to_state) = 'waiting' THEN turn + 1 ELSE turn END,
    reason = sqlc.narg(reason),
    summary = sqlc.narg(summary),
    last_turn_outcome = sqlc.arg(turn_outcome),
    deadline_at = sqlc.narg(deadline_at),
    closes_at = CASE WHEN sqlc.arg(to_state) = 'closed' THEN NULL ELSE closes_at END,
    closed_reason = CASE WHEN sqlc.arg(to_state) = 'closed' THEN sqlc.narg(closed_reason) ELSE closed_reason END,
    authorized_step_hash = NULL,
    authorized_limit = FALSE,
    updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND state IN (SELECT value FROM json_each(sqlc.arg(from_states)))
  AND (attempt = sqlc.narg(attempt) OR sqlc.narg(attempt) IS NULL)
  AND (instance = sqlc.narg(instance) OR sqlc.narg(instance) IS NULL)
  AND (deadline_at <= sqlc.narg(due_by) OR sqlc.narg(due_by) IS NULL)
  AND (claimed_at < sqlc.narg(claimed_before) OR sqlc.narg(claimed_before) IS NULL);

-- The only writer of ended thread states (closed, cancelled, expired).
-- name: ClosePeerThread :execrows
UPDATE peer_requests
SET state = sqlc.arg(to_state),
    closed_reason = sqlc.narg(closed_reason),
    deadline_at = NULL,
    closes_at = NULL,
    authorized_step_hash = NULL,
    authorized_limit = FALSE,
    updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND state IN (SELECT value FROM json_each(sqlc.arg(from_states)))
  AND (closes_at <= sqlc.narg(closes_by) OR sqlc.narg(closes_by) IS NULL);

-- Reply to an idle thread: moves idle -> waiting for the next turn.
-- name: WakePeerThread :execrows
UPDATE peer_requests
SET state = 'waiting', turn = turn + 1, reason = NULL, summary = NULL,
    deadline_at = sqlc.arg(deadline_at), updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND state = 'idle';

-- Touch updated_at when a reply arrives on an active (non-idle) open thread.
-- name: TouchPeerThread :exec
UPDATE peer_requests SET updated_at = sqlc.arg(now) WHERE id = sqlc.arg(id);

-- name: ListPeerRequestsInState :many
SELECT * FROM peer_requests WHERE target = ? AND state = ? ORDER BY created_at, id;

-- Non-ended requests whose turn deadline is due.
-- name: ListDuePeerRequests :many
SELECT * FROM peer_requests WHERE deadline_at IS NOT NULL AND deadline_at <= ? ORDER BY deadline_at, id;

-- Open threads whose 7-day closes_at is due.
-- name: ListClosingPeerThreads :many
SELECT * FROM peer_requests WHERE closes_at IS NOT NULL AND closes_at <= ? ORDER BY closes_at, id;

-- name: ListPeerHostsRunning :many
SELECT DISTINCT target FROM peer_requests WHERE state = 'running' ORDER BY target;

-- Ended requests past retention that no request still names as parent
-- (parent_id restricts). Run until it deletes nothing to clear a chain.
-- name: PrunePeerRequests :execrows
DELETE FROM peer_requests
WHERE peer_requests.state IN (SELECT value FROM json_each(sqlc.arg(ended_states)))
  AND peer_requests.updated_at < sqlc.arg(cutoff)
  AND peer_requests.id NOT IN (SELECT c.parent_id FROM peer_requests c WHERE c.parent_id IS NOT NULL);

-- parked -> approved is a decision's compare-and-set on the round and
-- fingerprint it was signed for; records the exact per-claim authorization
-- (step hash or limit extension) and raises the allowance for a limit park.
-- name: ApprovePeerRequest :execrows
UPDATE peer_requests
SET state = 'approved', deadline_at = sqlc.arg(deadline_at), updated_at = sqlc.arg(now),
    authorized_step_hash = CASE WHEN park_kind = 'step' THEN step_hash ELSE NULL END,
    authorized_limit = CASE WHEN park_kind = 'limit' THEN TRUE ELSE FALSE END,
    allowance_usd = allowance_usd + sqlc.arg(add_usd), allowance_seconds = allowance_seconds + sqlc.arg(add_seconds)
WHERE id = sqlc.arg(id) AND state IN (SELECT value FROM json_each(sqlc.arg(from_states)))
  AND approval_cycles = sqlc.arg(round) AND fingerprint = sqlc.arg(fingerprint);

-- A whole-thread approval, in the transaction that approved its round:
-- the thread is granted from that round on (docs/threads.md).
-- name: GrantPeerRequest :execrows
UPDATE peer_requests SET granted_round = approval_cycles, granted_scope = 'thread'
WHERE id = sqlc.arg(id) AND state = 'approved' AND approval_cycles = sqlc.arg(round)
  AND park_grantable AND granted_round IS NULL;

-- Record the last applied decision on the row (single replay guard).
-- name: RecordPeerRequestDecision :exec
UPDATE peer_requests
SET decided_round = sqlc.arg(round),
    decided_fingerprint = sqlc.arg(fingerprint),
    decided_scope = sqlc.arg(scope),
    decided_decision = sqlc.arg(decision)
WHERE id = sqlc.arg(id);

-- An approver change clears every grant of a thread not ended: the phone
-- that signed it no longer decides.
-- name: ClearPeerRequestGrants :execrows
UPDATE peer_requests SET granted_round = NULL, granted_scope = NULL
WHERE granted_round IS NOT NULL
  AND state IN (SELECT value FROM json_each(sqlc.arg(open_states)));

-- Every parked request: an approver change moves each to a new round.
-- name: ListParkedPeerRequests :many
SELECT * FROM peer_requests WHERE state = 'parked' ORDER BY updated_at, id;

-- parked at round -> parked at the next round, not prompted yet, with that
-- round's fingerprint.
-- name: ReroundPeerRequest :execrows
UPDATE peer_requests
SET approval_cycles = approval_cycles + 1, fingerprint = sqlc.arg(fingerprint), notified_at = NULL, prompt_id = NULL,
    updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND state = 'parked' AND approval_cycles = sqlc.arg(round);

-- Parked requests whose approval prompt was never delivered.
-- name: ListUnnotifiedParkedPeerRequests :many
SELECT * FROM peer_requests WHERE state = 'parked' AND notified_at IS NULL ORDER BY updated_at, id;

-- name: SetPeerRequestNotified :execrows
UPDATE peer_requests SET notified_at = sqlc.arg(now), prompt_id = sqlc.narg(prompt_id)
WHERE id = sqlc.arg(id) AND state = 'parked' AND approval_cycles = sqlc.arg(round) AND notified_at IS NULL;

-- Requests, newest first, optionally filtered by state and/or host (sender or target).
-- name: ListPeerRequests :many
SELECT * FROM peer_requests
WHERE (state = sqlc.narg(state) OR sqlc.narg(state) IS NULL)
  AND (sender = sqlc.narg(host) OR target = sqlc.narg(host) OR sqlc.narg(host) IS NULL)
ORDER BY created_at DESC, id LIMIT sqlc.arg(limit);

-- Thread messages (peer_thread_messages).

-- name: InsertThreadMessage :exec
INSERT INTO peer_thread_messages (thread_id, seq, side, text, turn_outcome, turn_reason, created_at, delivered_at, read_at)
VALUES (sqlc.arg(thread_id), sqlc.arg(seq), sqlc.arg(side), sqlc.arg(text),
        sqlc.narg(turn_outcome), sqlc.narg(turn_reason),
        sqlc.arg(created_at), sqlc.narg(delivered_at), sqlc.narg(read_at));

-- name: MaxThreadMessageSeq :one
SELECT CAST(COALESCE(MAX(seq), 0) AS INTEGER) AS max_seq FROM peer_thread_messages WHERE thread_id = ?;

-- name: ListThreadMessages :many
SELECT * FROM peer_thread_messages WHERE thread_id = ? ORDER BY seq;

-- name: ListThreadMessagesUpTo :many
SELECT * FROM peer_thread_messages WHERE thread_id = sqlc.arg(thread_id) AND seq <= sqlc.arg(max_seq) ORDER BY seq;

-- name: ListUndeliveredStarterMessages :many
SELECT * FROM peer_thread_messages
WHERE thread_id = ? AND side = 'starter' AND delivered_at IS NULL
ORDER BY seq;

-- name: MarkStarterMessagesDelivered :execrows
UPDATE peer_thread_messages SET delivered_at = sqlc.arg(now)
WHERE thread_id = sqlc.arg(thread_id) AND side = 'starter' AND delivered_at IS NULL;

-- name: MarkStarterMessagesRead :execrows
UPDATE peer_thread_messages SET read_at = sqlc.arg(now)
WHERE thread_id = sqlc.arg(thread_id) AND side = 'starter' AND delivered_at IS NOT NULL AND read_at IS NULL;

-- name: MarkTargetMessagesRead :execrows
UPDATE peer_thread_messages SET read_at = sqlc.arg(now)
WHERE thread_id = sqlc.arg(thread_id) AND side = 'target' AND read_at IS NULL;

-- name: CountThreadMessagesByIDs :many
SELECT thread_id, COUNT(*) AS cnt
FROM peer_thread_messages
WHERE thread_id IN (SELECT value FROM json_each(sqlc.arg(ids)))
GROUP BY thread_id;

-- Files (peer_files): names, sizes and hashes of the files a starter
-- message carries; the bytes go from host to host.

-- name: InsertPeerFile :exec
INSERT INTO peer_files (thread_id, seq, name, size, sha256, from_host, to_host, state, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListThreadFiles :many
SELECT * FROM peer_files WHERE thread_id = ? ORDER BY seq, name;

-- name: GetPeerFile :one
SELECT * FROM peer_files WHERE thread_id = ? AND seq = ? AND sha256 = ?;

-- pending -> received or failed, once.
-- name: SetPeerFileState :execrows
UPDATE peer_files SET state = sqlc.arg(state), received_at = sqlc.narg(received_at)
WHERE thread_id = sqlc.arg(thread_id) AND seq = sqlc.arg(seq) AND sha256 = sqlc.arg(sha256) AND state = 'pending';

-- name: CountUnreceivedPeerFiles :one
SELECT COUNT(*) FROM peer_files WHERE thread_id = ? AND state <> 'received';

-- The pending files host pushes or receives: a starter's files while their
-- turn is receiving (until its deadline), and the target's result files
-- posted after result_cutoff (for an hour).
-- name: ListOpenPeerFilesForHost :many
SELECT f.thread_id, f.seq, f.name, f.size, f.sha256, f.from_host, f.to_host, f.created_at, r.deadline_at,
       CAST(f.from_host = r.target AS INTEGER) AS result
FROM peer_files f JOIN peer_requests r ON r.id = f.thread_id
WHERE f.state = 'pending'
  AND (f.from_host = sqlc.arg(host) OR f.to_host = sqlc.arg(host))
  AND ((f.from_host = r.sender AND r.state = 'receiving')
    OR (f.from_host = r.target AND f.created_at > sqlc.arg(result_cutoff)))
ORDER BY f.created_at, f.thread_id, f.seq, f.name;

-- receiving -> waiting once every file is in. Keeps deadline_at: the files
-- and the queue share one 24 h window.
-- name: MarkPeerThreadReceived :execrows
UPDATE peer_requests SET state = 'waiting', updated_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND state IN (SELECT value FROM json_each(sqlc.arg(from_states)));

-- name: GetMeta :one
SELECT value FROM meta WHERE key = ?;

-- name: SetMeta :exec
INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value;

-- name: DeleteMeta :exec
DELETE FROM meta WHERE key = ?;

-- name: GetPeerRole :one
SELECT role FROM peer_roles WHERE host = ?;

-- Pins a host name's role; it only rises (limited to trusted).
-- name: PinPeerRole :exec
INSERT INTO peer_roles (host, role) VALUES (?, ?)
ON CONFLICT (host) DO UPDATE SET role = 'trusted' WHERE excluded.role = 'trusted';
