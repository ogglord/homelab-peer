-- Step 5 after schema.sql: peer threads (docs/threads.md). Rebuilds
-- peer_requests to add thread states (idle, closed), thread lifetime
-- (closes_at, closed_reason), explicit per-claim authorization
-- (authorized_step_hash, authorized_limit), session cost tracking
-- (session_spent_usd), parked_seq, granted_scope, and scope=thread; adds
-- peer_thread_messages and backfills existing requests as closed threads.
-- Back up the hub database before deploying this step.

CREATE TABLE peer_requests_new (
    id                   TEXT    PRIMARY KEY CHECK (length(id) BETWEEN 1 AND 64),
    sender               TEXT    NOT NULL CHECK (length(sender) BETWEEN 1 AND 64),
    target               TEXT    NOT NULL CHECK (length(target) BETWEEN 1 AND 64),
    text                 TEXT    NOT NULL CHECK (length(text) BETWEEN 1 AND 16384),
    state                TEXT    NOT NULL CHECK (state IN ('waiting', 'delivered', 'running', 'parked', 'approved', 'idle', 'closed', 'cancelled', 'expired')),
    attempt              INTEGER NOT NULL DEFAULT 0,
    turn                 INTEGER NOT NULL DEFAULT 1 CHECK (turn >= 1),
    instance             TEXT    CHECK (length(instance) <= 128),
    run_token_hash       TEXT    CHECK (length(run_token_hash) <= 64),
    delivered_at         INTEGER,
    claimed_at           INTEGER,
    deadline_at          INTEGER,
    closes_at            INTEGER,
    closed_reason        TEXT    CHECK (length(closed_reason) <= 64),
    approval_cycles      INTEGER NOT NULL DEFAULT 0 CHECK (approval_cycles >= 0),
    tool                 TEXT    CHECK (length(tool) <= 128),
    step                 TEXT    CHECK (length(step) <= 8192),
    step_hash            TEXT    CHECK (length(step_hash) <= 64),
    authorized_step_hash TEXT    CHECK (length(authorized_step_hash) <= 64),
    authorized_limit     BOOLEAN NOT NULL DEFAULT FALSE,
    parked_seq           INTEGER CHECK (parked_seq >= 1),
    notified_at          INTEGER,
    parent_id            TEXT    CHECK (length(parent_id) <= 64) REFERENCES peer_requests (id) ON DELETE RESTRICT,
    reason               TEXT    CHECK (reason IN ('listener_lost', 'timeout', 'run_failed', 'no_output', 'invalid_output', 'gate_unverified')),
    summary              TEXT    CHECK (length(summary) <= 4096),
    last_turn_outcome    TEXT    CHECK (last_turn_outcome IN ('done', 'failed', 'denied', 'expired')),
    created_at           INTEGER NOT NULL,
    updated_at           INTEGER NOT NULL,
    park_kind            TEXT    CHECK (park_kind IN ('step', 'limit')),
    fingerprint          TEXT    CHECK (length(fingerprint) <= 64),
    park_reason          TEXT    CHECK (length(park_reason) <= 300),
    spent_usd            REAL    NOT NULL DEFAULT 0 CHECK (spent_usd >= 0),
    session_spent_usd    REAL    NOT NULL DEFAULT 0 CHECK (session_spent_usd >= 0),
    used_seconds         INTEGER NOT NULL DEFAULT 0 CHECK (used_seconds >= 0),
    allowance_usd        REAL    NOT NULL DEFAULT 10 CHECK (allowance_usd >= 0),
    allowance_seconds    INTEGER NOT NULL DEFAULT 7200 CHECK (allowance_seconds >= 0),
    prompt_id            TEXT    CHECK (length(prompt_id) <= 128),
    repo                 TEXT    CHECK (length(repo) <= 64),
    park_grantable       BOOLEAN NOT NULL DEFAULT FALSE,
    granted_round        INTEGER CHECK (granted_round >= 1),
    granted_scope        TEXT    CHECK (granted_scope IN ('thread')),
    decided_round        INTEGER CHECK (decided_round >= 1),
    decided_fingerprint  TEXT    CHECK (length(decided_fingerprint) <= 64),
    decided_scope        TEXT    CHECK (decided_scope IN ('step', 'thread')),
    decided_decision     TEXT    CHECK (decided_decision IN ('approve', 'deny')),
    require_approval     BOOLEAN NOT NULL DEFAULT FALSE,
    CHECK ((deadline_at IS NULL) = (state IN ('idle', 'closed', 'cancelled', 'expired'))),
    CHECK ((closes_at IS NULL) = (state IN ('closed', 'cancelled', 'expired'))),
    CHECK ((granted_round IS NULL) = (granted_scope IS NULL)),
    CHECK (state <> 'running' OR (instance IS NOT NULL AND run_token_hash IS NOT NULL AND claimed_at IS NOT NULL))
);

INSERT INTO peer_requests_new (
    id, sender, target, text, state, attempt, turn, instance, run_token_hash,
    delivered_at, claimed_at, deadline_at, closes_at, closed_reason,
    approval_cycles, tool, step, step_hash, authorized_step_hash, authorized_limit,
    parked_seq, notified_at, parent_id, reason, summary, last_turn_outcome,
    created_at, updated_at, park_kind, fingerprint, park_reason,
    spent_usd, session_spent_usd, used_seconds, allowance_usd, allowance_seconds,
    prompt_id, repo, park_grantable, granted_round, granted_scope,
    decided_round, decided_fingerprint, decided_scope, decided_decision, require_approval
) SELECT
    id, sender, target, text,
    CASE WHEN state IN ('done', 'failed', 'denied') THEN 'closed' ELSE state END,
    attempt, 1, instance, run_token_hash,
    delivered_at, claimed_at,
    CASE WHEN state IN ('done', 'failed', 'denied', 'cancelled', 'expired') THEN NULL ELSE COALESCE(deadline_at, created_at + 86400000) END,
    CASE WHEN state IN ('done', 'failed', 'denied', 'cancelled', 'expired') THEN NULL ELSE created_at + 604800000 END,
    CASE
        WHEN state IN ('done', 'failed', 'denied') THEN 'migrated'
        WHEN state IN ('cancelled', 'expired') THEN state
        ELSE NULL
    END,
    approval_cycles, tool, step, step_hash,
    CASE WHEN state = 'approved' AND park_kind = 'step' THEN step_hash ELSE NULL END,
    CASE WHEN state = 'approved' AND park_kind = 'limit' THEN TRUE ELSE FALSE END,
    CASE WHEN state = 'parked' THEN 1 ELSE NULL END,
    notified_at, parent_id, reason, summary,
    CASE WHEN state IN ('done', 'failed', 'denied') THEN state ELSE NULL END,
    created_at, updated_at, park_kind, fingerprint, park_reason,
    spent_usd, spent_usd, used_seconds, allowance_usd, allowance_seconds,
    prompt_id, repo, park_grantable, granted_round,
    CASE WHEN granted_round IS NOT NULL THEN 'thread' ELSE NULL END,
    decided_round, decided_fingerprint,
    CASE WHEN decided_scope = 'request' THEN 'thread' ELSE decided_scope END,
    decided_decision, require_approval
FROM peer_requests;

DROP TABLE peer_requests;
ALTER TABLE peer_requests_new RENAME TO peer_requests;

CREATE INDEX peer_requests_target_state ON peer_requests (target, state, deadline_at);
CREATE INDEX peer_requests_deadline ON peer_requests (deadline_at) WHERE deadline_at IS NOT NULL;
CREATE INDEX peer_requests_closes ON peer_requests (closes_at) WHERE closes_at IS NOT NULL;
CREATE INDEX peer_requests_token ON peer_requests (run_token_hash) WHERE run_token_hash IS NOT NULL;
CREATE INDEX peer_requests_parent ON peer_requests (parent_id) WHERE parent_id IS NOT NULL;

CREATE TABLE peer_thread_messages (
    thread_id    TEXT    NOT NULL REFERENCES peer_requests (id) ON DELETE CASCADE,
    seq          INTEGER NOT NULL CHECK (seq >= 1),
    side         TEXT    NOT NULL CHECK (side IN ('starter', 'target')),
    text         TEXT    NOT NULL CHECK (length(text) BETWEEN 1 AND 16384),
    turn_outcome TEXT    CHECK (turn_outcome IN ('done', 'failed', 'denied', 'expired')),
    turn_reason  TEXT    CHECK (turn_reason IN ('listener_lost', 'timeout', 'run_failed', 'no_output', 'invalid_output', 'gate_unverified')),
    created_at   INTEGER NOT NULL,
    delivered_at INTEGER,
    read_at      INTEGER,
    PRIMARY KEY (thread_id, seq)
);
CREATE INDEX peer_thread_messages_unread ON peer_thread_messages (thread_id, side, delivered_at, read_at);

INSERT INTO peer_thread_messages (thread_id, seq, side, text, created_at, delivered_at, read_at)
SELECT id, 1, 'starter', text, created_at, claimed_at, claimed_at
FROM peer_requests;

INSERT INTO peer_thread_messages (thread_id, seq, side, text, turn_outcome, turn_reason, created_at, delivered_at, read_at)
SELECT id, 2, 'target',
       COALESCE(NULLIF(summary, ''), COALESCE(reason, last_turn_outcome)),
       last_turn_outcome, reason, updated_at, updated_at, NULL
FROM peer_requests
WHERE last_turn_outcome IS NOT NULL;
