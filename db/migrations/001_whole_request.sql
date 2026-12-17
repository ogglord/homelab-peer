-- Step 1 after schema.sql: whole-request approvals
-- (docs/whole-request-approval.md).
--
-- park_grantable: the current park may take a whole-request approval (a step
-- park the listener's untrusted-sender rule caused); every park writes it.
-- granted_round: the round whose approval granted the whole request, NULL
-- for none; an approver change clears it on every request not ended.
ALTER TABLE peer_requests ADD COLUMN park_grantable BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE peer_requests ADD COLUMN granted_round INTEGER CHECK (granted_round >= 1);
