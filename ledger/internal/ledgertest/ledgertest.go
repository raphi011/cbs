// Package ledgertest gives a test its own migrated Ledger database.
package ledgertest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/raphi011/cbs/ledger/db"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
	"github.com/raphi011/cbs/platform/testdb"
)

// Epoch is where every test clock starts. Partitions exist for its month
// and the Months that follow.
var Epoch = time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)

const Months = 12

// DB is one test's database, reached through the service's roles. Passwords
// are the dev ones from compose/initdb.
type DB struct {
	Name      string
	Owner     *pgxpool.Pool // ledger_owner: migrations, partitions, tenants
	App       *pgxpool.Pool // ledger_app: what the service runs as
	Redaction *pgxpool.Pool // ledger_redaction
	Clock     *clock.Test
}

// DSN returns the connection string of one of the ledger roles.
func DSN(database, role string) string { return testdb.DSN(database, role, role) }

// Template is the migrated database with partitions for the test clock's range.
func Template() testdb.Template {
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
		panic(err)
	}
	from, to := Epoch, Epoch.AddDate(0, Months, 0)
	return testdb.Template{
		Name:  "ledger",
		Key:   hex.EncodeToString(h.Sum(nil)) + from.String() + to.String(),
		Owner: "ledger_owner",
		Build: func(ctx context.Context, database string) error {
			dsn := DSN(database, "ledger_owner")
			if err := db.Migrate(ctx, dsn); err != nil {
				return err
			}
			conn, err := pgx.Connect(ctx, dsn)
			if err != nil {
				return err
			}
			defer conn.Close(ctx)
			return db.EnsurePartitions(ctx, conn, from, to)
		},
	}
}

func New(t testing.TB) *DB {
	t.Helper()
	name := testdb.New(t, Template())
	return &DB{
		Name:      name,
		Owner:     testdb.Pool(t, DSN(name, "ledger_owner")),
		App:       testdb.Pool(t, DSN(name, "ledger_app")),
		Redaction: testdb.Pool(t, DSN(name, "ledger_redaction")),
		Clock:     clock.NewTest(Epoch),
	}
}

// NewTenant registers a tenant, as the owner role, and returns its id.
func (d *DB) NewTenant(t testing.TB) id.ID {
	t.Helper()
	tenantID := id.New(d.Clock)
	if _, err := d.Owner.Exec(context.Background(), "INSERT INTO tenants VALUES ($1, 'active')", tenantID); err != nil {
		t.Fatal(err)
	}
	return tenantID
}

// Exec runs one statement in its own transaction as the pool's role, with
// the tenant set.
func Exec(pool *pgxpool.Pool, tenantID id.ID, sql string, args ...any) (rows int64, err error) {
	r := tenant.Router{Default: pool}
	err = r.InTx(tenant.With(context.Background(), tenantID), func(tx pgx.Tx) error {
		tag, err := tx.Exec(context.Background(), sql, args...)
		rows = tag.RowsAffected()
		return err
	})
	return rows, err
}
