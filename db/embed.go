// Package db holds the hub's SQL: the schema the store applies and the
// queries sqlc generates internal/store from.
package db

import (
	"embed"
	"io/fs"
	"sort"
)

// Schema is the schema of a fresh database at user_version 2, before the
// steps in Migrations.
//
//go:embed schema.sql
var Schema string

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations are the numbered steps after Schema, in order; the store counts
// those applied in meta (schema_steps). A step is never edited once
// deployed; a change is a new step. Every step is additive, so an older hub
// binary keeps working on the result and a rollback needs no restore: new
// columns with a default or NULL, new tables and indexes; no renames, drops,
// or new constraints on existing rows. sqlc lists columns explicitly, so
// older queries ignore new columns.
func Migrations() []string {
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		panic(err) // the pattern is fixed
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, n := range names {
		b, err := migrations.ReadFile(n)
		if err != nil {
			panic(err) // embedded
		}
		out = append(out, string(b))
	}
	return out
}
