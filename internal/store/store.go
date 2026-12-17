// Package store is the hub's SQLite database: the sqlc queries generated
// from db/queries, the schema in db/schema.sql, transactions and the
// retention prune.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"time"

	_ "modernc.org/sqlite" // registers the pure-Go "sqlite" driver

	"github.com/ogglord/homelab-peer/db"
)

// schemaVersion is PRAGMA user_version of a database this binary creates or
// migrates to. It rises only for a change an older binary cannot run on
// (migrate1to2 rebuilds a table to change its CHECKs). The additive steps in
// db.Migrations come after it and do not raise it: an older binary at the
// same version keeps working on a database a newer one moved forward, so
// rolling the hub back needs no restore.
const schemaVersion = 2

// metaSchemaSteps is the meta key counting the db.Migrations steps applied.
const metaSchemaSteps = "schema_steps"

// Retention: terminal requests and their messages, and standalone status,
// go after 90 days; message outcomes (the idempotency window) after 7.
const (
	MessageRetention = 90 * 24 * time.Hour
	OutcomeRetention = 7 * 24 * time.Hour
)

// Store is the hub's database. It is safe for concurrent use.
type Store struct {
	db *sql.DB
	q  *Queries
}

// Open opens the database at path, creating it with the schema when it is
// new.
func Open(ctx context.Context, path string) (*Store, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	qv := url.Values{}
	qv.Add("_pragma", "journal_mode(WAL)")
	qv.Add("_pragma", "busy_timeout(5000)")
	qv.Add("_pragma", "synchronous(NORMAL)")
	qv.Add("_pragma", "foreign_keys(ON)")
	qv.Set("_txlock", "immediate")
	u := url.URL{Scheme: "file", Path: abs, RawQuery: qv.Encode()}
	sdb, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	if err := initSchema(ctx, sdb); err != nil {
		sdb.Close()
		return nil, fmt.Errorf("store: open %s: %w", abs, err)
	}
	return &Store{db: sdb, q: New(sdb)}, nil
}

func initSchema(ctx context.Context, sdb *sql.DB) error {
	if err := initVersion(ctx, sdb); err != nil {
		return err
	}
	return applySteps(ctx, sdb)
}

// applySteps applies the db.Migrations steps the database has not had, in
// one transaction, and records their count.
func applySteps(ctx context.Context, sdb *sql.DB) error {
	tx, err := sdb.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := New(tx)
	applied := 0
	if raw, err := q.GetMeta(ctx, metaSchemaSteps); err == nil {
		if applied, err = strconv.Atoi(raw); err != nil || applied < 0 {
			return fmt.Errorf("meta %s is %q, not a step count", metaSchemaSteps, raw)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// A newer binary may have applied steps this one does not know: they
	// are additive, so the database still serves this binary's queries.
	steps := db.Migrations()
	if applied >= len(steps) {
		return nil
	}
	for i := applied; i < len(steps); i++ {
		if _, err := tx.ExecContext(ctx, steps[i]); err != nil {
			return fmt.Errorf("schema step %d: %w", i+1, err)
		}
	}
	if err := q.SetMeta(ctx, SetMetaParams{Key: metaSchemaSteps, Value: strconv.Itoa(len(steps))}); err != nil {
		return err
	}
	return tx.Commit()
}

// initVersion brings the database to schemaVersion: the schema on an empty
// one, migrate1to2 on one at version 1.
func initVersion(ctx context.Context, sdb *sql.DB) error {
	var v int
	if err := sdb.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	switch v {
	case schemaVersion:
		return nil
	case 0:
		tx, err := sdb.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, db.Schema); err != nil {
			return fmt.Errorf("schema: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			return err
		}
		return tx.Commit()
	case 1:
		return migrate1to2(ctx, sdb)
	default:
		return fmt.Errorf("schema version %d, this binary knows %d", v, schemaVersion)
	}
}

// migrate1to2 rebuilds peer_requests to add the 'cancelled' terminal state to
// its CHECK constraints and the optional repo column for named checkouts.
func migrate1to2(ctx context.Context, sdb *sql.DB) error {
	conn, err := sdb.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return fmt.Errorf("migrate 1->2: disable foreign_keys: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON") }()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var v int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v == schemaVersion {
		return nil
	}
	if v != 1 {
		return fmt.Errorf("migrate 1->2: unexpected schema version %d", v)
	}

	const stmts = `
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
    repo              TEXT CHECK (length(repo) <= 64),
    CHECK ((expires_at IS NULL) = (state IN ('done', 'failed', 'denied', 'expired', 'cancelled'))),
    CHECK ((reason IS NOT NULL) = (state = 'failed')),
    CHECK (state <> 'running' OR (instance IS NOT NULL AND run_token_hash IS NOT NULL AND claimed_at IS NOT NULL))
);
INSERT INTO peer_requests_new (
    id, sender, target, text, state, attempt, instance, run_token_hash,
    delivered_at, claimed_at, expires_at, approval_cycles, tool, step, step_hash,
    notified_at, parent_id, reason, summary, created_at, updated_at, park_kind,
    fingerprint, park_reason, spent_usd, used_seconds, allowance_usd, allowance_seconds, prompt_id
) SELECT
    id, sender, target, text, state, attempt, instance, run_token_hash,
    delivered_at, claimed_at, expires_at, approval_cycles, tool, step, step_hash,
    notified_at, parent_id, reason, summary, created_at, updated_at, park_kind,
    fingerprint, park_reason, spent_usd, used_seconds, allowance_usd, allowance_seconds, prompt_id
FROM peer_requests;
DROP TABLE peer_requests;
ALTER TABLE peer_requests_new RENAME TO peer_requests;
CREATE INDEX peer_requests_target_state ON peer_requests (target, state, expires_at);
CREATE INDEX peer_requests_expires ON peer_requests (expires_at) WHERE expires_at IS NOT NULL;
CREATE INDEX peer_requests_token ON peer_requests (run_token_hash) WHERE run_token_hash IS NOT NULL;
CREATE INDEX peer_requests_parent ON peer_requests (parent_id) WHERE parent_id IS NOT NULL;
PRAGMA user_version = 2;
`
	if _, err := tx.ExecContext(ctx, stmts); err != nil {
		return fmt.Errorf("migrate 1->2: %w", err)
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("migrate 1->2: foreign_key_check: %w", err)
	}
	hasViolation := rows.Next()
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		return fmt.Errorf("migrate 1->2: foreign_key_check: %w", rerr)
	}
	if hasViolation {
		return errors.New("migrate 1->2: foreign_key_check found violations")
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("migrate 1->2 commit: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		return fmt.Errorf("migrate 1->2: re-enable foreign_keys: %w", err)
	}
	return nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Queries returns the generated queries bound to the pool (autocommit).
func (s *Store) Queries() *Queries { return s.q }

// Tx runs fn in a write transaction (BEGIN IMMEDIATE), committing if fn
// returns nil and rolling back otherwise.
func (s *Store) Tx(ctx context.Context, fn func(*Queries) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(s.q.WithTx(tx)); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Meta returns the meta value for key; ok is false if unset.
func (s *Store) Meta(ctx context.Context, key string) (string, bool, error) {
	v, err := s.q.GetMeta(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// SetMeta upserts a meta value.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	return s.q.SetMeta(ctx, SetMetaParams{Key: key, Value: value})
}

// PruneStats reports rows removed by Prune.
type PruneStats struct {
	Requests, Messages, Outcomes int64
}

// Prune deletes what is past retention at now: terminal requests no
// remaining request names as parent (repeated until none goes, leaf first,
// since parent_id restricts), then messages that belong to no remaining
// request, then outcomes. The hub's expiry sweep runs before it, so a due
// request ends with its result message before the prune looks at it.
func (s *Store) Prune(ctx context.Context, now time.Time) (PruneStats, error) {
	cutoff := now.Add(-MessageRetention).UnixMilli()
	var st PruneStats
	err := s.Tx(ctx, func(q *Queries) error {
		st = PruneStats{}
		for {
			n, err := q.PrunePeerRequests(ctx, cutoff)
			if err != nil {
				return err
			}
			if n == 0 {
				break
			}
			st.Requests += n
		}
		var err error
		if st.Messages, err = q.PrunePeerMessages(ctx, cutoff); err != nil {
			return err
		}
		st.Outcomes, err = q.PrunePeerOutcomes(ctx, now.Add(-OutcomeRetention).UnixMilli())
		return err
	})
	return st, err
}
