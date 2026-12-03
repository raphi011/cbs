// Package gatewaytest gives a test its own migrated Gateway database.
package gatewaytest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"testing"

	"github.com/raphi011/cbs/gateway/db"
	"github.com/raphi011/cbs/platform/testdb"
)

// DSN returns the connection string of one of the Gateway's roles. Passwords
// are the dev ones from compose/initdb.
func DSN(database, role string) string { return testdb.DSN(database, role, role) }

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
	return testdb.New(t, testdb.Template{
		Name: "gateway", Key: hex.EncodeToString(h.Sum(nil)), Owner: "gateway_owner",
		Build: func(ctx context.Context, database string) error {
			return db.Migrate(ctx, DSN(database, "gateway_owner"))
		},
	})
}
