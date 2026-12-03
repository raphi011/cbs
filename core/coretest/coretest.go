// Package coretest gives a test its own migrated Core database.
package coretest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"testing"
	"time"

	"github.com/raphi011/cbs/core/db"
	"github.com/raphi011/cbs/platform/testdb"
)

// DSN returns the connection string of one of Core's roles. Passwords are
// the dev ones from compose/initdb.
func DSN(database, role string) string { return testdb.DSN(database, role, role) }

// The outbox has partitions for the days the test clocks reach, as the
// Ledger's test databases have for its months.
var partitionsFrom, partitionsTo = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)

// New creates a migrated database and returns its name.
func New(t testing.TB) (database string) {
	t.Helper()
	h := sha256.New()
	err := fs.WalkDir(db.Migrations(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(db.Migrations(), path)
		h.Write([]byte(path))
		h.Write(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	h.Write([]byte(partitionsFrom.String() + partitionsTo.String()))
	return testdb.New(t, testdb.Template{
		Name: "core", Key: hex.EncodeToString(h.Sum(nil)), Owner: "core_owner",
		Build: func(ctx context.Context, database string) error {
			if err := db.Migrate(ctx, DSN(database, "core_owner")); err != nil {
				return err
			}
			return db.EnsurePartitions(ctx, DSN(database, "core_owner"), partitionsFrom, partitionsTo)
		},
	})
}
