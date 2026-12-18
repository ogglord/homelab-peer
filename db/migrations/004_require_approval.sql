-- Step 4 after schema.sql: per-request --require-approval flag, forcing a
-- request from a trusted sender through the same per-step/whole-request phone
-- approval gate as UntrustedSender.
ALTER TABLE peer_requests ADD COLUMN require_approval BOOLEAN NOT NULL DEFAULT FALSE;
