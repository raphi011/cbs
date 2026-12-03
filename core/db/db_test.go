package db_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/raphi011/cbs/core/coretest"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
	"github.com/raphi011/cbs/platform/testdb"
)

// Every table except tenants has forced row-level security, and core_app
// can neither change nor delete a row of an append-only table.
func TestSecurity(t *testing.T) {
	ctx := context.Background()
	app := testdb.Pool(t, coretest.DSN(coretest.New(t), "core_app"))

	rows, _ := app.Query(ctx, `SELECT relname::text FROM pg_class
		WHERE relnamespace = 'public'::regnamespace AND relkind = 'r' AND NOT (relrowsecurity AND relforcerowsecurity)
		ORDER BY 1`)
	open, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"goose_db_version", "tenants"}; !slices.Equal(open, want) {
		t.Errorf("tables without forced row-level security: %v, want %v", open, want)
	}

	// With a tenant set, so that the policy can be evaluated at all.
	router := tenant.Router{Default: app}
	as := tenant.With(ctx, id.New(clock.System{}))
	for _, table := range []string{"product_versions", "account_state_history", "command_log"} {
		for _, statement := range []string{"UPDATE " + table + " SET tenant_id = tenant_id", "DELETE FROM " + table, "TRUNCATE " + table} {
			err := router.InTx(as, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, statement)
				return err
			})
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
				t.Errorf("%s: want a permission error, got %v", statement, err)
			}
		}
	}
	// With no tenant set nothing can be written, and a tenant cannot write
	// a row of another.
	const insert = "INSERT INTO products VALUES (gen_random_uuid(), gen_random_uuid(), 'x', 'current_account')"
	if _, err := app.Exec(ctx, insert); err == nil {
		t.Error("insert without a tenant succeeded")
	}
	if err := router.InTx(as, func(tx pgx.Tx) error { _, err := tx.Exec(ctx, insert); return err }); err == nil {
		t.Error("insert for another tenant succeeded")
	}
}
