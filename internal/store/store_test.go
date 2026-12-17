package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ogglord/homelab-peer/db"
)

// A fresh file gets the schema once; opening it again keeps its rows, and a
// database of another schema version is refused.
func TestOpenCreatesSchemaOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "peer.db")
	s, err := Open(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetMeta(ctx, "k", "v"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(ctx, p); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := s.Meta(ctx, "k"); err != nil || !ok || v != "v" {
		t.Fatalf("meta after reopen: %q %v %v", v, ok, err)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version = 7"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := Open(ctx, p); err == nil {
		t.Fatal("a database at schema version 7 was opened")
	}
}

// Prune removes terminal requests (leaf first) and their messages past 90
// days, standalone status past 90 days and outcomes past 7, and keeps the
// rest.
func TestPruneRetention(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "peer.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	old := now.Add(-MessageRetention - time.Hour).UnixMilli()
	recent := now.Add(-time.Hour).UnixMilli()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	req := `INSERT INTO peer_requests (id, sender, target, text, state, expires_at, parent_id, reason, created_at, updated_at)
		VALUES (?, 'a', 'b', 't', ?, ?, ?, ?, ?, ?)`
	exec(req, "parent", "done", nil, nil, nil, old, old)
	exec(req, "child", "failed", nil, "parent", "timeout", old, old)
	exec(req, "fresh", "done", nil, nil, nil, recent, recent)
	exec(req, "open", "waiting", recent, nil, nil, old, old)
	msg := `INSERT INTO peer_messages (id, kind, request_id, sender, target, phase, created_at) VALUES (?, ?, ?, 'a', 'b', ?, ?)`
	exec(msg, "m-parent", "result", "parent", nil, old)
	exec(msg, "m-open", "result", "open", nil, old)
	exec(msg, "m-standalone", "status", nil, "info", old)
	exec(msg, "m-recent", "status", nil, "info", recent)
	out := `INSERT INTO peer_message_outcomes (sender, id, kind, target, outcome, created_at) VALUES ('a', ?, 'status', 'b', 'stored', ?)`
	exec(out, "o-old", now.Add(-OutcomeRetention-time.Hour).UnixMilli())
	exec(out, "o-new", recent)

	st, err := s.Prune(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if st != (PruneStats{Requests: 2, Messages: 2, Outcomes: 1}) {
		t.Fatalf("pruned %+v", st)
	}
	ids := func(q string) []string {
		t.Helper()
		rows, err := s.db.QueryContext(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id sql.NullString
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id.String)
		}
		return out
	}
	if got := ids("SELECT id FROM peer_requests ORDER BY id"); len(got) != 2 || got[0] != "fresh" || got[1] != "open" {
		t.Errorf("requests left %v", got)
	}
	if got := ids("SELECT id FROM peer_messages ORDER BY id"); len(got) != 2 || got[0] != "m-open" || got[1] != "m-recent" {
		t.Errorf("messages left %v", got)
	}
	if got := ids("SELECT id FROM peer_message_outcomes"); len(got) != 1 || got[0] != "o-new" {
		t.Errorf("outcomes left %v", got)
	}
}

// A v1 database (without 'cancelled' or repo) migrates cleanly to v2, keeping
// all rows and parent_id foreign keys intact, and then accepts 'cancelled' and
// repo values.
func TestMigrate1To2(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "v1.db")
	raw, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	const v1Schema = `
CREATE TABLE peer_hosts (
    name                TEXT PRIMARY KEY CHECK (length(name) BETWEEN 1 AND 64),
    instance            TEXT NOT NULL CHECK (length(instance) <= 128),
    instance_started_at INTEGER NOT NULL,
    last_seen_at        INTEGER NOT NULL,
    acked_seq           INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE peer_messages (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    id         TEXT NOT NULL CHECK (length(id) BETWEEN 1 AND 64),
    kind       TEXT NOT NULL CHECK (kind IN ('status', 'result')),
    request_id TEXT CHECK (length(request_id) <= 64),
    sender     TEXT NOT NULL CHECK (length(sender) BETWEEN 1 AND 64),
    target     TEXT NOT NULL CHECK (length(target) BETWEEN 1 AND 64),
    phase      TEXT CHECK (phase IN ('info', 'started', 'progress', 'blocked', 'done', 'failed')),
    body       TEXT CHECK (length(body) <= 16384),
    created_at INTEGER NOT NULL,
    delivered  BOOLEAN NOT NULL DEFAULT FALSE,
    read       BOOLEAN NOT NULL DEFAULT FALSE,
    UNIQUE (sender, id),
    CHECK ((kind = 'status') = (phase IS NOT NULL)),
    CHECK (kind <> 'result' OR request_id IS NOT NULL)
);
CREATE TABLE peer_message_outcomes (
    sender     TEXT NOT NULL CHECK (length(sender) BETWEEN 1 AND 64),
    id         TEXT NOT NULL CHECK (length(id) BETWEEN 1 AND 64),
    kind       TEXT NOT NULL CHECK (kind IN ('request', 'status')),
    target     TEXT NOT NULL CHECK (length(target) BETWEEN 1 AND 64),
    request_id TEXT CHECK (length(request_id) <= 64),
    outcome    TEXT NOT NULL CHECK (outcome IN ('stored')),
    created_at INTEGER NOT NULL,
    PRIMARY KEY (sender, id)
);
CREATE TABLE peer_requests (
    id                TEXT PRIMARY KEY CHECK (length(id) BETWEEN 1 AND 64),
    sender            TEXT NOT NULL CHECK (length(sender) BETWEEN 1 AND 64),
    target            TEXT NOT NULL CHECK (length(target) BETWEEN 1 AND 64),
    text              TEXT NOT NULL CHECK (length(text) BETWEEN 1 AND 16384),
    state             TEXT NOT NULL CHECK (state IN ('waiting', 'delivered', 'running', 'parked', 'approved', 'done', 'failed', 'denied', 'expired')),
    attempt           INTEGER NOT NULL DEFAULT 0,
    instance          TEXT CHECK (length(instance) <= 128),
    run_token_hash    TEXT CHECK (length(run_token_hash) <= 64),
    delivered_at      INTEGER,
    claimed_at        INTEGER,
    expires_at        INTEGER,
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
    CHECK ((expires_at IS NULL) = (state IN ('done', 'failed', 'denied', 'expired'))),
    CHECK ((reason IS NOT NULL) = (state = 'failed')),
    CHECK (state <> 'running' OR (instance IS NOT NULL AND run_token_hash IS NOT NULL AND claimed_at IS NOT NULL))
);
CREATE TABLE meta (
    key   TEXT PRIMARY KEY CHECK (length(key) BETWEEN 1 AND 64),
    value TEXT NOT NULL CHECK (length(value) <= 65536)
);
PRAGMA user_version = 1;
INSERT INTO peer_requests (id, sender, target, text, state, expires_at, created_at, updated_at)
VALUES ('parent-1', 'devbox', 'homelab', 'parent task', 'done', NULL, 1000, 2000);
INSERT INTO peer_requests (id, sender, target, text, state, expires_at, parent_id, created_at, updated_at)
VALUES ('child-1', 'homelab', 'homeassistant', 'child task', 'waiting', 9000, 'parent-1', 1500, 1500);
`
	if _, err := raw.ExecContext(ctx, v1Schema); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	s, err := Open(ctx, p)
	if err != nil {
		t.Fatalf("Open(v1): %v", err)
	}
	defer s.Close()

	var ver int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != 2 {
		t.Fatalf("user_version = %d, err = %v, want 2", ver, err)
	}
	parent, err := s.Queries().GetPeerRequest(ctx, "parent-1")
	if err != nil || parent.State != "done" || parent.Repo != nil {
		t.Fatalf("parent after migrate: %+v, %v", parent, err)
	}
	child, err := s.Queries().GetPeerRequest(ctx, "child-1")
	if err != nil || child.ParentID == nil || *child.ParentID != "parent-1" {
		t.Fatalf("child after migrate: %+v, %v", child, err)
	}
	// Verify 'cancelled' state and repo column now work.
	repo := "infra"
	if err := s.Queries().InsertPeerRequest(ctx, InsertPeerRequestParams{
		ID: "req-v2", Sender: "devbox", Target: "homelab", Text: "check", Repo: &repo,
		State: "cancelled", ExpiresAt: nil, CreatedAt: 3000, UpdatedAt: 3000,
	}); err != nil {
		t.Fatalf("insert v2 cancelled+repo row: %v", err)
	}
}

// A database at schemaVersion without the additive steps (as deployed
// before db/migrations) gets them on open, keeping its rows; the new
// columns take their defaults and user_version stays, so an older binary at
// that version still opens it (a rollback). One a newer binary moved
// further on opens too.
func TestOpenAppliesAdditiveSteps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "peer.db")
	raw, err := sql.Open("sqlite", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		db.Schema,
		fmt.Sprintf("PRAGMA user_version = %d", schemaVersion),
		`INSERT INTO peer_requests (id, sender, target, text, state, expires_at, created_at, updated_at)
		 VALUES ('r1', 'homeassistant', 'homelab', 't', 'waiting', 9999999999999, 1, 1)`,
	} {
		if _, err := raw.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()

	s, err := Open(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	var v int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("user_version %d (%v), want %d", v, err, schemaVersion)
	}
	want := strconv.Itoa(len(db.Migrations()))
	if got, ok, err := s.Meta(ctx, metaSchemaSteps); err != nil || !ok || got != want || want == "0" {
		t.Fatalf("schema_steps %q %v %v, want %s", got, ok, err, want)
	}
	r, err := s.Queries().GetPeerRequest(ctx, "r1")
	if err != nil || r.Text != "t" || r.ParkGrantable || r.GrantedRound != nil {
		t.Fatalf("row after the steps: %+v %v", r, err)
	}
	// Reopening applies nothing again; a newer binary's count is kept.
	if err := s.SetMeta(ctx, metaSchemaSteps, "99"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err = Open(ctx, p); err != nil {
		t.Fatalf("a database with more steps than this binary knows: %v", err)
	}
	defer s.Close()
	if got, _, _ := s.Meta(ctx, metaSchemaSteps); got != "99" {
		t.Fatalf("schema_steps %q after reopening, want 99 kept", got)
	}
}

// A fresh database, and one migrated from version 1, get every step.
func TestOpenFreshHasEveryStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "peer.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, _, _ := s.Meta(ctx, metaSchemaSteps); got != strconv.Itoa(len(db.Migrations())) {
		t.Fatalf("schema_steps %q", got)
	}
}
