-- Step 6 after schema.sql: files with requests (docs/p2p-data-plane.md,
-- phase 1). Rebuilds peer_requests to add the turn state receiving (a
-- starter message's files are on their way to the target) and the failure
-- reason file_failed, rebuilds peer_thread_messages for the same reason, and
-- adds peer_files: each file's name, size and SHA-256, never its bytes.
-- Back up the hub database before deploying this step.

CREATE TABLE peer_requests_new (
    id                   TEXT    PRIMARY KEY CHECK (length(id) BETWEEN 1 AND 64),
    sender               TEXT    NOT NULL CHECK (length(sender) BETWEEN 1 AND 64),
    target               TEXT    NOT NULL CHECK (length(target) BETWEEN 1 AND 64),
    text                 TEXT    NOT NULL CHECK (length(text) BETWEEN 1 AND 16384),
    state                TEXT    NOT NULL CHECK (state IN ('receiving', 'waiting', 'delivered', 'running', 'parked', 'approved', 'idle', 'closed', 'cancelled', 'expired')),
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
    reason               TEXT    CHECK (reason IN ('listener_lost', 'timeout', 'run_failed', 'no_output', 'invalid_output', 'gate_unverified', 'file_failed')),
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
    id, sender, target, text, state, attempt, turn, instance, run_token_hash,
    delivered_at, claimed_at, deadline_at, closes_at, closed_reason,
    approval_cycles, tool, step, step_hash, authorized_step_hash, authorized_limit,
    parked_seq, notified_at, parent_id, reason, summary, last_turn_outcome,
    created_at, updated_at, park_kind, fingerprint, park_reason,
    spent_usd, session_spent_usd, used_seconds, allowance_usd, allowance_seconds,
    prompt_id, repo, park_grantable, granted_round, granted_scope,
    decided_round, decided_fingerprint, decided_scope, decided_decision, require_approval
FROM peer_requests;

DROP TABLE peer_requests;
ALTER TABLE peer_requests_new RENAME TO peer_requests;

CREATE INDEX peer_requests_target_state ON peer_requests (target, state, deadline_at);
CREATE INDEX peer_requests_deadline ON peer_requests (deadline_at) WHERE deadline_at IS NOT NULL;
CREATE INDEX peer_requests_closes ON peer_requests (closes_at) WHERE closes_at IS NOT NULL;
CREATE INDEX peer_requests_token ON peer_requests (run_token_hash) WHERE run_token_hash IS NOT NULL;
CREATE INDEX peer_requests_parent ON peer_requests (parent_id) WHERE parent_id IS NOT NULL;

CREATE TABLE peer_thread_messages_new (
    thread_id    TEXT    NOT NULL REFERENCES peer_requests (id) ON DELETE CASCADE,
    seq          INTEGER NOT NULL CHECK (seq >= 1),
    side         TEXT    NOT NULL CHECK (side IN ('starter', 'target')),
    text         TEXT    NOT NULL CHECK (length(text) BETWEEN 1 AND 16384),
    turn_outcome TEXT    CHECK (turn_outcome IN ('done', 'failed', 'denied', 'expired')),
    turn_reason  TEXT    CHECK (turn_reason IN ('listener_lost', 'timeout', 'run_failed', 'no_output', 'invalid_output', 'gate_unverified', 'file_failed')),
    created_at   INTEGER NOT NULL,
    delivered_at INTEGER,
    read_at      INTEGER,
    PRIMARY KEY (thread_id, seq)
);
INSERT INTO peer_thread_messages_new (thread_id, seq, side, text, turn_outcome, turn_reason, created_at, delivered_at, read_at)
SELECT thread_id, seq, side, text, turn_outcome, turn_reason, created_at, delivered_at, read_at FROM peer_thread_messages;
DROP TABLE peer_thread_messages;
ALTER TABLE peer_thread_messages_new RENAME TO peer_thread_messages;
CREATE INDEX peer_thread_messages_unread ON peer_thread_messages (thread_id, side, delivered_at, read_at);

-- One row per file of a starter message. from_host pushes it to to_host's
-- data port once the hub has announced it; state pending until the receiver
-- reports the bytes it got match size and sha256 (received), or the transfer
-- failed for good (failed).
CREATE TABLE peer_files (
    thread_id   TEXT    NOT NULL REFERENCES peer_requests (id) ON DELETE CASCADE,
    seq         INTEGER NOT NULL CHECK (seq >= 1),
    name        TEXT    NOT NULL CHECK (length(CAST(name AS BLOB)) BETWEEN 1 AND 128),
    size        INTEGER NOT NULL CHECK (size BETWEEN 0 AND 33554432),
    sha256      TEXT    NOT NULL CHECK (length(sha256) = 64),
    from_host   TEXT    NOT NULL CHECK (length(from_host) BETWEEN 1 AND 64),
    to_host     TEXT    NOT NULL CHECK (length(to_host) BETWEEN 1 AND 64),
    state       TEXT    NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'received', 'failed')),
    created_at  INTEGER NOT NULL,
    received_at INTEGER,
    PRIMARY KEY (thread_id, seq, sha256),
    UNIQUE (thread_id, seq, name)
);
CREATE INDEX peer_files_from ON peer_files (from_host) WHERE state = 'pending';
CREATE INDEX peer_files_to ON peer_files (to_host) WHERE state = 'pending';
