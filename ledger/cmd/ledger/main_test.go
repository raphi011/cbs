package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/raphi011/cbs/ledger/db"
	"github.com/raphi011/cbs/ledger/ledgertest"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/testdb"
)

func TestMaintain(t *testing.T) {
	ctx := context.Background()
	name := testdb.New(t, testdb.Template{Name: "ledger_empty", Owner: "ledger_owner"})
	dsn := ledgertest.DSN(name, "ledger_owner")
	c := clock.NewTest(time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC))

	partitions := func() int {
		t.Helper()
		var n int
		if err := testdb.Pool(t, dsn).QueryRow(ctx, "SELECT count(*) FROM pg_class WHERE relispartition AND relkind = 'r' AND relname NOT LIKE 'idempotency_keys%'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	perRun := len(db.PartitionedTables)

	// On an empty database: migrates, then November 2026 to May 2027.
	if err := maintain(ctx, dsn, c, 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	if got, want := partitions(), perRun*(db.MonthsAhead+1); got != want {
		t.Fatalf("%d partitions, want %d", got, want)
	}
	// The same day again: nothing new. The next month: one more per table.
	if err := maintain(ctx, dsn, c, 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	c.Advance(2 * time.Hour)
	if err := maintain(ctx, dsn, c, 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	if got, want := partitions(), perRun*(db.MonthsAhead+2); got != want {
		t.Fatalf("%d partitions after the month changed, want %d", got, want)
	}
	var last bool
	if err := testdb.Pool(t, dsn).QueryRow(ctx, "SELECT to_regclass('postings_y2027m06') IS NOT NULL").Scan(&last); err != nil || !last {
		t.Fatalf("postings_y2027m06 missing, %v", err)
	}

	// Idempotency keys: a partition per day, made ahead like the months, and
	// dropped once its day ended longer ago than the time keys are kept.
	keys := func(day string) (there bool) {
		t.Helper()
		if err := testdb.Pool(t, dsn).QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", db.KeyTable+"_d"+day).Scan(&there); err != nil {
			t.Fatal(err)
		}
		return there
	}
	if !keys("20261130") || !keys("20270630") {
		t.Fatal("key partitions of 30 November 2026 or 30 June 2027 missing")
	}
	// 2 December, 23:59: 30 November ended less than 48 hours ago.
	c.Advance(47*time.Hour - time.Minute)
	if err := maintain(ctx, dsn, c, 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	if !keys("20261130") {
		t.Fatal("keys of 30 November dropped inside the time they are kept")
	}
	c.Advance(time.Hour)
	if err := maintain(ctx, dsn, c, 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	if keys("20261130") || !keys("20261201") {
		t.Fatal("after 48 hours: keys of 30 November still there, or those of 1 December gone")
	}
}

func TestCreateTenant(t *testing.T) {
	ctx := context.Background()
	d := ledgertest.New(t)
	t.Setenv("LEDGER_OWNER_DSN", ledgertest.DSN(d.Name, "ledger_owner"))
	var out bytes.Buffer
	if err := run(ctx, []string{"admin", "create-tenant"}, &out); err != nil {
		t.Fatal(err)
	}
	var status string
	// The printed line is the id, and ledger_app sees the tenant as active.
	if err := d.App.QueryRow(ctx, "SELECT status FROM tenants WHERE tenant_id = $1", strings.TrimSuffix(out.String(), "\n")).Scan(&status); err != nil || status != "active" {
		t.Fatalf("tenant %q: status %q, %v", out.String(), status, err)
	}
	// The service role cannot create tenants.
	t.Setenv("LEDGER_OWNER_DSN", ledgertest.DSN(d.Name, "ledger_app"))
	if err := run(ctx, []string{"admin", "create-tenant"}, &out); err == nil {
		t.Fatal("ledger_app created a tenant")
	}
}
