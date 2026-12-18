-- Roles (docs/peer-hub-tailnet-identity.md). The untrusted-sender rule now
-- follows the sender's role, not its name: the hub marks every thread a
-- limited host starts, and every child its runs start, require_approval.
-- Mark the threads Home Assistant (the limited host) started before this
-- step, and their children, so an open one keeps parking.
UPDATE peer_requests SET require_approval = TRUE
WHERE sender = 'homeassistant'
   OR parent_id IN (SELECT id FROM peer_requests WHERE sender = 'homeassistant');

-- Each host name's role, pinned the first time a caller speaks for it: a
-- limited node may not speak for a name pinned trusted. The role only rises.
-- The names known today get the roles their capability gives them.
CREATE TABLE peer_roles (
    host TEXT PRIMARY KEY CHECK (length(host) BETWEEN 1 AND 64),
    role TEXT NOT NULL CHECK (role IN ('trusted', 'limited'))
);
INSERT OR IGNORE INTO peer_roles (host, role)
SELECT name, CASE name WHEN 'homeassistant' THEN 'limited' ELSE 'trusted' END
FROM (SELECT name FROM peer_hosts UNION SELECT sender FROM peer_requests UNION SELECT sender FROM peer_messages);
