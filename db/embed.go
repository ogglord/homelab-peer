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
// deployed; a change is a new step. A step may rebuild a table
// (docs/adr/0001-no-mixed-fleets.md): back up the database before deploying
// one, and roll back by restoring the backup.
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
