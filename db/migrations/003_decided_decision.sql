-- Step 3 after schema.sql: record the last applied approval decision on the
-- request row as the single replay guard (docs/request-lifecycle.md, step 3)
-- and drop the poller's separate applied-decisions list.
ALTER TABLE peer_requests ADD COLUMN decided_round INTEGER CHECK (decided_round >= 1);
ALTER TABLE peer_requests ADD COLUMN decided_fingerprint TEXT CHECK (length(decided_fingerprint) BETWEEN 1 AND 64);
ALTER TABLE peer_requests ADD COLUMN decided_scope TEXT CHECK (decided_scope IN ('step', 'request'));
ALTER TABLE peer_requests ADD COLUMN decided_decision TEXT CHECK (decided_decision IN ('approve', 'deny'));
DELETE FROM meta WHERE key = 'hemma_applied_decisions';
