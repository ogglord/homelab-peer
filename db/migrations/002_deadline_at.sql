-- Step 2 after schema.sql: rename expires_at to deadline_at via a table
-- rebuild (docs/request-lifecycle.md). Back up the hub database before
-- deploying this step.
CREATE TABLE peer_requests_new (
    id                TEXT PRIMARY KEY CHECK (length(id) BETWEEN 1 AND 64),
    sender            TEXT NOT NULL CHECK (length(sender) BETWEEN 1 AND 64),
    target            TEXT NOT NULL CHECK (length(target) BETWEEN 1 AND 64),
    text              TEXT NOT NULL CHECK (length(text) BETWEEN 1 AND 16384),
    state             TEXT NOT NULL CHECK (state IN ('waiting', 'delivered', 'running', 'parked', 'approved', 'done', 'failed', 'denied', 'expired', 'cancelled')),
    attempt           INTEGER NOT NULL DEFAULT 0,
    instance          TEXT CHECK (length(instance) <= 128),
    run_token_hash    TEXT CHECK (length(run_token_hash) <= 64),
    delivered_at      INTEGER,
    claimed_at        INTEGER,
    deadline_at       INTEGER,
    approval_cycles   INTEGER NOT NULL DEFAULT 0 CHECK (approval_cycles >= 0),
    tool              TEXT CHECK (length(tool) <= 128),
    step              TEXT CHECK (length(step) <= 8192),
    step_hash         TEXT CHECK (length(step_hash) <= 64),
    notified_at       INTEGER,
    parent_id         TEXT CHECK (length(parent_id) <= 64) REFERENCES peer_requests (id) ON DELETE RESTRICT,
    reason            TEXT CHECK (reason IN ('listener_lost', 'timeout', 'run_failed', 'no_output', 'invalid_output', 'gate_unverified')),
    summary           TEXT CHECK (length(summary) <= 4096),
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL,
    park_kind         TEXT CHECK (park_kind IN ('step', 'limit')),
    fingerprint       TEXT CHECK (length(fingerprint) <= 64),
    park_reason       TEXT CHECK (length(park_reason) <= 300),
    spent_usd         REAL NOT NULL DEFAULT 0 CHECK (spent_usd >= 0),
    used_seconds      INTEGER NOT NULL DEFAULT 0 CHECK (used_seconds >= 0),
    allowance_usd     REAL NOT NULL DEFAULT 10 CHECK (allowance_usd >= 0),
    allowance_seconds INTEGER NOT NULL DEFAULT 7200 CHECK (allowance_seconds >= 0),
    prompt_id         TEXT CHECK (length(prompt_id) <= 128),
    repo              TEXT CHECK (length(repo) <= 64),
    park_grantable    BOOLEAN NOT NULL DEFAULT FALSE,
    granted_round     INTEGER CHECK (granted_round >= 1),
    CHECK ((deadline_at IS NULL) = (state IN ('done', 'failed', 'denied', 'expired', 'cancelled'))),
    CHECK ((reason IS NOT NULL) = (state = 'failed')),
    CHECK (state <> 'running' OR (instance IS NOT NULL AND run_token_hash IS NOT NULL AND claimed_at IS NOT NULL))
);

INSERT INTO peer_requests_new (
    id, sender, target, text, state, attempt, instance, run_token_hash,
    delivered_at, claimed_at, deadline_at, approval_cycles, tool, step, step_hash,
    notified_at, parent_id, reason, summary, created_at, updated_at, park_kind,
    fingerprint, park_reason, spent_usd, used_seconds, allowance_usd, allowance_seconds,
    prompt_id, repo, park_grantable, granted_round
) SELECT
    id, sender, target, text, state, attempt, instance, run_token_hash,
    delivered_at, claimed_at, expires_at, approval_cycles, tool, step, step_hash,
    notified_at, parent_id, reason, summary, created_at, updated_at, park_kind,
    fingerprint, park_reason, spent_usd, used_seconds, allowance_usd, allowance_seconds,
    prompt_id, repo, park_grantable, granted_round
FROM peer_requests;

DROP TABLE peer_requests;
ALTER TABLE peer_requests_new RENAME TO peer_requests;

CREATE INDEX peer_requests_target_state ON peer_requests (target, state, deadline_at);
CREATE INDEX peer_requests_deadline ON peer_requests (deadline_at) WHERE deadline_at IS NOT NULL;
CREATE INDEX peer_requests_token ON peer_requests (run_token_hash) WHERE run_token_hash IS NOT NULL;
CREATE INDEX peer_requests_parent ON peer_requests (parent_id) WHERE parent_id IS NOT NULL;
