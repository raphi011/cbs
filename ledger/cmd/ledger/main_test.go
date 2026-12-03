package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/raphi011/cbs/ledger/db"
	"github.com/raphi011/cbs/ledger/internal/ledgertest"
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
		if err := testdb.Pool(t, dsn).QueryRow(ctx, "SELECT count(*) FROM pg_class WHERE relispartition AND relkind = 'r'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	perRun := len(db.PartitionedTables)

	// On an empty database: migrates, then November 2026 to May 2027.
	if err := maintain(ctx, dsn, c); err != nil {
		t.Fatal(err)
	}
	if got, want := partitions(), perRun*(db.MonthsAhead+1); got != want {
		t.Fatalf("%d partitions, want %d", got, want)
	}
	// The same day again: nothing new. The next month: one more per table.
	if err := maintain(ctx, dsn, c); err != nil {
		t.Fatal(err)
	}
	c.Advance(2 * time.Hour)
	if err := maintain(ctx, dsn, c); err != nil {
		t.Fatal(err)
	}
	if got, want := partitions(), perRun*(db.MonthsAhead+2); got != want {
		t.Fatalf("%d partitions after the month changed, want %d", got, want)
	}
	var last bool
	if err := testdb.Pool(t, dsn).QueryRow(ctx, "SELECT to_regclass('postings_y2027m06') IS NOT NULL").Scan(&last); err != nil || !last {
		t.Fatalf("postings_y2027m06 missing, %v", err)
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

func TestParseFieldKeys(t *testing.T) {
	a, b := strings.Repeat("0a", 32), strings.Repeat("0b", 32)
	keys, err := parseFieldKeys("new:" + a + ",old:" + b)
	if err != nil || keys.CurrentID != "new" || len(keys.Keys) != 2 || keys.Keys["new"][0] != 0x0a || keys.Keys["old"][0] != 0x0b {
		t.Fatalf("got %+v, %v", keys, err)
	}
	for _, bad := range []string{"", "k1", "k1:zz", ":" + a, "k1:" + a[:62], "k1:" + a + ",k1:" + b, "k1:" + a + ","} {
		if _, err := parseFieldKeys(bad); err == nil {
			t.Errorf("%q accepted", bad)
		} else if strings.Contains(err.Error(), a[:8]) {
			t.Errorf("%q: the error repeats key material: %v", bad, err)
		}
	}
}
