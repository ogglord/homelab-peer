// Package store is the hub's SQLite database: the sqlc queries generated
// from db/queries, the schema in db/schema.sql, transactions and the
// retention prune.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // registers the pure-Go "sqlite" driver

	"github.com/ogglord/homelab-peer/db"
)

// schemaVersion is PRAGMA user_version of a database this binary opens or
// creates. Steps in db.Migrations follow and are counted in meta.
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
	return openDSN(ctx, u.String(), abs)
}

var (
	memTemplateOnce sync.Once
	memTemplateSQL  string
	memTemplateErr  error
)

func memTemplate() (string, error) {
	memTemplateOnce.Do(func() {
		ctx := context.Background()
		sdb, err := sql.Open("sqlite", "file::memory:?_pragma=foreign_keys(ON)")
		if err != nil {
			memTemplateErr = err
			return
		}
		defer sdb.Close()
		sdb.SetMaxOpenConns(1)
		if err := initSchema(ctx, sdb); err != nil {
			memTemplateErr = err
			return
		}
		rows, err := sdb.QueryContext(ctx,
			`SELECT sql FROM sqlite_master WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%' ORDER BY CASE type WHEN 'table' THEN 0 ELSE 1 END, rowid`)
		if err != nil {
			memTemplateErr = err
			return
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				memTemplateErr = err
				return
			}
			b.WriteString(s)
			b.WriteString(";\n")
		}
		if err := rows.Err(); err != nil {
			memTemplateErr = err
			return
		}
		fmt.Fprintf(&b, "PRAGMA user_version = %d;\nINSERT INTO meta (key, value) VALUES ('%s', '%d');\n",
			schemaVersion, metaSchemaSteps, len(db.Migrations()))
		memTemplateSQL = b.String()
	})
	return memTemplateSQL, memTemplateErr
}

// OpenMemory opens a fresh in-memory SQLite database with the current migrated
// schema applied, safe for concurrent goroutines (used by tests).
func OpenMemory(ctx context.Context) (*Store, error) {
	tmpl, err := memTemplate()
	if err != nil {
		return nil, fmt.Errorf("store: open memory: %w", err)
	}
	qv := url.Values{}
	qv.Add("_pragma", "busy_timeout(5000)")
	qv.Add("_pragma", "foreign_keys(ON)")
	qv.Set("_txlock", "immediate")
	sdb, err := sql.Open("sqlite", "file::memory:?"+qv.Encode())
	if err != nil {
		return nil, err
	}
	// A single connection keeps :memory: shared across goroutines without
	// shared-cache table-lock (SQLITE_LOCKED) errors.
	sdb.SetMaxOpenConns(1)
	if _, err := sdb.ExecContext(ctx, tmpl); err != nil {
		sdb.Close()
		return nil, fmt.Errorf("store: open memory: %w", err)
	}
	return &Store{db: sdb, q: New(sdb)}, nil
}

func openDSN(ctx context.Context, dsn, label string) (*Store, error) {
	sdb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := initSchema(ctx, sdb); err != nil {
		sdb.Close()
		return nil, fmt.Errorf("store: open %s: %w", label, err)
	}
	return &Store{db: sdb, q: New(sdb)}, nil
}

func initSchema(ctx context.Context, sdb *sql.DB) error {
	if err := initVersion(ctx, sdb); err != nil {
		return err
	}
	return applySteps(ctx, sdb)
}

func readAppliedSteps(ctx context.Context, q *Queries) (int, error) {
	raw, err := q.GetMeta(ctx, metaSchemaSteps)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	applied, err := strconv.Atoi(raw)
	if err != nil || applied < 0 {
		return 0, fmt.Errorf("meta %s is %q, not a step count", metaSchemaSteps, raw)
	}
	return applied, nil
}

// applySteps applies the db.Migrations steps the database has not had, in
// one transaction with foreign_keys disabled outside the transaction so a
// step may rebuild a table, verified by PRAGMA foreign_key_check before
// commit.
func applySteps(ctx context.Context, sdb *sql.DB) error {
	steps := db.Migrations()
	applied, err := readAppliedSteps(ctx, New(sdb))
	if err != nil {
		return err
	}
	if applied > len(steps) {
		return fmt.Errorf("schema steps %d, this binary knows %d", applied, len(steps))
	}
	if applied == len(steps) {
		return nil
	}

	conn, err := sdb.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return fmt.Errorf("schema steps: disable foreign_keys: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON") }()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	q := New(tx)
	applied, err = readAppliedSteps(ctx, q)
	if err != nil {
		return err
	}
	if applied > len(steps) {
		return fmt.Errorf("schema steps %d, this binary knows %d", applied, len(steps))
	}
	if applied == len(steps) {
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
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("schema steps: foreign_key_check: %w", err)
	}
	hasViolation := rows.Next()
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		return fmt.Errorf("schema steps: foreign_key_check: %w", rerr)
	}
	if hasViolation {
		return errors.New("schema steps: foreign_key_check found violations")
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		return fmt.Errorf("schema steps: re-enable foreign_keys: %w", err)
	}
	return nil
}

// initVersion installs the schema on an empty database and verifies an
// existing one is at schemaVersion.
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
	default:
		return fmt.Errorf("schema version %d, this binary knows %d", v, schemaVersion)
	}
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

// TableSQL returns the CREATE TABLE statement of table name in sqlite_master.
func (s *Store) TableSQL(ctx context.Context, name string) (string, error) {
	var ddl string
	err := s.db.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?", name).Scan(&ddl)
	return ddl, err
}

// Prune deletes what is past retention at now: ended requests (states in
// endedStates) no remaining request names as parent (repeated until none
// goes, leaf first, since parent_id restricts), then messages that belong to
// no remaining request, then outcomes. The hub's expiry sweep runs before it,
// so a due request ends with its result message before the prune looks at it.
func (s *Store) Prune(ctx context.Context, now time.Time, endedStates []string) (PruneStats, error) {
	cutoff := now.Add(-MessageRetention).UnixMilli()
	endedJSON, err := json.Marshal(endedStates)
	if err != nil {
		return PruneStats{}, err
	}
	var st PruneStats
	err = s.Tx(ctx, func(q *Queries) error {
		st = PruneStats{}
		for {
			n, err := q.PrunePeerRequests(ctx, PrunePeerRequestsParams{EndedStates: string(endedJSON), Cutoff: cutoff})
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
