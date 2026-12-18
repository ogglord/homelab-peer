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
	s.Close()
	for _, bad := range []int{1, 7} {
		raw, err := sql.Open("sqlite", p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", bad)); err != nil {
			t.Fatal(err)
		}
		raw.Close()
		if _, err := Open(ctx, p); err == nil {
			t.Fatalf("a database at schema version %d was opened", bad)
		}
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
	req := `INSERT INTO peer_requests (id, sender, target, text, state, deadline_at, closes_at, parent_id, reason, created_at, updated_at)
		VALUES (?, 'a', 'b', 't', ?, ?, ?, ?, ?, ?, ?)`
	exec(req, "parent", "closed", nil, nil, nil, nil, old, old)
	exec(req, "child", "cancelled", nil, nil, "parent", "timeout", old, old)
	exec(req, "fresh", "closed", nil, nil, nil, nil, recent, recent)
	exec(req, "open", "waiting", recent, recent, nil, nil, old, old)
	msg := `INSERT INTO peer_messages (id, kind, request_id, sender, target, phase, created_at) VALUES (?, ?, ?, 'a', 'b', ?, ?)`
	exec(msg, "m-parent", "result", "parent", nil, old)
	exec(msg, "m-open", "result", "open", nil, old)
	exec(msg, "m-standalone", "status", nil, "info", old)
	exec(msg, "m-recent", "status", nil, "info", recent)
	out := `INSERT INTO peer_message_outcomes (sender, id, kind, target, outcome, created_at) VALUES ('a', ?, 'status', 'b', 'stored', ?)`
	exec(out, "o-old", now.Add(-OutcomeRetention-time.Hour).UnixMilli())
	exec(out, "o-new", recent)

	st, err := s.Prune(ctx, now, []string{"closed", "expired", "cancelled"})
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

// A database at schemaVersion without the migration steps (or partway through
// them) gets the remaining steps on open, keeping its rows and foreign keys
// across table rebuilds; a database with more steps than this binary knows is
// refused.
func TestOpenAppliesSteps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p := filepath.Join(t.TempDir(), "peer.db")
	raw, err := sql.Open("sqlite", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	steps := db.Migrations()
	for _, q := range []string{
		db.Schema,
		fmt.Sprintf("PRAGMA user_version = %d", schemaVersion),
		steps[0], // 001_whole_request.sql already applied (prod state before step 2)
		`INSERT INTO meta (key, value) VALUES ('schema_steps', '1')`,
		`INSERT INTO meta (key, value) VALUES ('hemma_applied_decisions', '[]')`,
		`INSERT INTO peer_requests (id, sender, target, text, state, expires_at, created_at, updated_at, park_grantable, granted_round)
		 VALUES ('parent', 'homeassistant', 'homelab', 'p', 'done', NULL, 1, 1, 1, 1)`,
		`INSERT INTO peer_requests (id, sender, target, text, state, expires_at, parent_id, created_at, updated_at)
		 VALUES ('child', 'homelab', 'homeassistant', 'c', 'waiting', 9999999999999, 'parent', 2, 2)`,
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
	want := strconv.Itoa(len(steps))
	if got, ok, err := s.Meta(ctx, metaSchemaSteps); err != nil || !ok || got != want || want == "0" {
		t.Fatalf("schema_steps %q %v %v, want %s", got, ok, err, want)
	}
	parent, err := s.Queries().GetPeerRequest(ctx, "parent")
	if err != nil || parent.Text != "p" || parent.State != "closed" || !parent.ParkGrantable || parent.GrantedRound == nil || *parent.GrantedRound != 1 || parent.GrantedScope == nil || *parent.GrantedScope != "thread" || parent.DeadlineAt != nil || parent.ClosesAt != nil || parent.DecidedRound != nil {
		t.Fatalf("parent after rebuild: %+v %v", parent, err)
	}
	parentMsgs, err := s.Queries().ListThreadMessages(ctx, "parent")
	if err != nil || len(parentMsgs) != 2 || parentMsgs[0].Side != "starter" || parentMsgs[0].Text != "p" || parentMsgs[1].Side != "target" || parentMsgs[1].TurnOutcome == nil || *parentMsgs[1].TurnOutcome != "done" {
		t.Fatalf("parent thread messages after backfill: %+v %v", parentMsgs, err)
	}
	if _, ok, err := s.Meta(ctx, "hemma_applied_decisions"); err != nil || ok {
		t.Fatalf("hemma_applied_decisions remained after migration: ok=%v err=%v", ok, err)
	}
	child, err := s.Queries().GetPeerRequest(ctx, "child")
	if err != nil || child.ParentID == nil || *child.ParentID != "parent" || child.DeadlineAt == nil || *child.DeadlineAt != 9999999999999 || child.ClosesAt == nil {
		t.Fatalf("child after rebuild: %+v %v", child, err)
	}
	childMsgs, err := s.Queries().ListThreadMessages(ctx, "child")
	if err != nil || len(childMsgs) != 1 || childMsgs[0].Side != "starter" || childMsgs[0].Text != "c" {
		t.Fatalf("child thread messages after backfill: %+v %v", childMsgs, err)
	}
	// Self-referencing FK survives the table rebuild and foreign_keys is back ON.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM peer_requests WHERE id = 'parent'`); err == nil {
		t.Fatal("deleting referenced parent succeeded; FK enforcement did not survive rebuild")
	}
	// A database migrated by a newer binary is refused.
	if err := s.SetMeta(ctx, metaSchemaSteps, "99"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err = Open(ctx, p); err == nil {
		t.Fatal("a database with more steps than this binary knows was opened")
	}
}

// A fresh database gets every migration step.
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
