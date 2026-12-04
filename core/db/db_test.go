package db_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"

	"github.com/raphi011/cbs/core/coretest"
	"github.com/raphi011/cbs/core/db"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
	"github.com/raphi011/cbs/platform/testdb"
)

// Every table except tenants, staff_roles and River's has forced row-level security,
// and core_app can neither change nor delete a row of an append-only table.
func TestSecurity(t *testing.T) {
	ctx := context.Background()
	app := testdb.Pool(t, coretest.DSN(coretest.New(t), "core_app"))

	rows, _ := app.Query(ctx, `SELECT relname::text FROM pg_class
		WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p') AND NOT relispartition AND NOT (relrowsecurity AND relforcerowsecurity)
		ORDER BY 1`)
	open, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	// River's tables are bookkeeping across tenants, like goose's.
	want := []string{"goose_db_version", "river_job", "river_leader", "river_notification", "river_queue", "staff_roles", "tenants"}
	if !slices.Equal(open, want) {
		t.Errorf("tables without forced row-level security: %v, want %v", open, want)
	}

	// With a tenant set, so that the policy can be evaluated at all.
	router := tenant.Router{Default: app}
	as := tenant.With(ctx, id.New(clock.System{}))
	// staff_roles is not append-only: core_app cannot write it at all.
	for _, table := range []string{"product_versions", "account_state_history", "command_log", "read_audit", "outbox", "identifier_history", "staff_roles"} {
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
	if _, err := app.Exec(ctx, "INSERT INTO staff_roles VALUES ('someone', gen_random_uuid(), 'maker')"); err == nil {
		t.Error("core_app gave someone a role")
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

// The outbox is Core's published interface: the publication has it and
// nothing else, inserts only, under the parent's name; the relay role reads
// it and nothing else; and core_app reaches its partitions only through
// the parent, where the policy is.
func TestOutboxPublication(t *testing.T) {
	ctx := context.Background()
	database := coretest.New(t)
	owner := testdb.Pool(t, coretest.DSN(database, "core_owner"))
	column := func(sql string) []string {
		t.Helper()
		rows, _ := owner.Query(ctx, sql)
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	var ins, upd, del, trunc, viaRoot, allTables bool
	err := owner.QueryRow(ctx, "SELECT pubinsert, pubupdate, pubdelete, pubtruncate, pubviaroot, puballtables FROM pg_publication WHERE pubname = 'core_events'").
		Scan(&ins, &upd, &del, &trunc, &viaRoot, &allTables)
	if err != nil || !ins || upd || del || trunc || !viaRoot || allTables {
		t.Errorf("publication options: insert=%v update=%v delete=%v truncate=%v via_root=%v all_tables=%v, %v", ins, upd, del, trunc, viaRoot, allTables, err)
	}
	want := []string{"outbox"}
	if got := column("SELECT tablename::text FROM pg_publication_tables WHERE pubname = 'core_events' ORDER BY 1"); !slices.Equal(got, want) {
		t.Errorf("published tables %v, want %v", got, want)
	}
	const relations = "SELECT relname::text FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p') AND "
	if got := column(relations + "has_table_privilege('core_relay', oid, 'SELECT') ORDER BY 1"); !slices.Equal(got, want) {
		t.Errorf("core_relay may read %v, want %v", got, want)
	}
	if got := column(relations + "has_table_privilege('core_relay', oid, 'INSERT, UPDATE, DELETE, TRUNCATE')"); len(got) != 0 {
		t.Errorf("core_relay may write %v", got)
	}
	if got := column(relations + "relispartition AND has_table_privilege('core_app', oid, 'SELECT, INSERT, UPDATE, DELETE, TRUNCATE')"); len(got) != 0 {
		t.Errorf("core_app reaches partitions directly: %v", got)
	}
	// A day has one partition, and making them again changes nothing.
	const days = "SELECT count(*)::text FROM pg_inherits WHERE inhparent = 'outbox'::regclass"
	before := column(days)
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := db.EnsurePartitions(ctx, coretest.DSN(database, "core_owner"), from, from.AddDate(0, 0, 2)); err != nil {
		t.Fatal(err)
	}
	if after := column(days); before[0] != "396" || after[0] != before[0] {
		t.Errorf("partitions: %s, then %s; want 396 for 2026-01-01 to 2027-01-31", before[0], after[0])
	}
	if err := db.EnsurePartitions(ctx, coretest.DSN(database, "core_owner"), from.AddDate(2, 0, 0), from.AddDate(2, 0, 1)); err != nil {
		t.Fatal(err)
	}
	if got := column("SELECT pg_get_expr(relpartbound, oid) FROM pg_class WHERE relname = 'outbox_20280102'"); len(got) != 1 ||
		got[0] != "FOR VALUES FROM ('2028-01-02 00:00:00+00') TO ('2028-01-03 00:00:00+00')" {
		t.Errorf("bounds of the partition of 2028-01-02: %v", got)
	}
}

// Old days of the outbox are dropped whole, and only once the relay's slot
// has confirmed a position after everything in them.
func TestDropPartitions(t *testing.T) {
	ctx := context.Background()
	database := coretest.New(t)
	ownerDSN := coretest.DSN(database, "core_owner")
	owner, relay := testdb.Pool(t, ownerDSN), testdb.Pool(t, coretest.DSN(database, "core_relay"))
	tenantID := "019bc186-de00-7000-8000-000000000001"
	insert := func(day string) error {
		_, err := owner.Exec(ctx, `WITH t AS (SELECT set_config('cbs.tenant_id', $1, false))
			INSERT INTO outbox SELECT $1::uuid, $2::timestamptz, gen_random_uuid(), 'account.closed', gen_random_uuid(), 1, '\x00' FROM t`, tenantID, day+" 12:00:00+00")
		return err
	}
	partitions := func() int {
		t.Helper()
		var n int
		if err := owner.QueryRow(ctx, "SELECT count(*) FROM pg_inherits WHERE inhparent = 'outbox'::regclass").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := time.Date(2026, 1, 4, 15, 0, 0, 0, time.UTC) // the first three days are old
	all := partitions()

	// No relay has ever read the outbox: everything stays.
	if dropped, err := db.DropPartitions(ctx, ownerDSN, before, time.Second); !errors.Is(err, db.ErrNotPublished) || len(dropped) != 0 || partitions() != all {
		t.Fatalf("without a slot: dropped %v, %v", dropped, err)
	}
	slot, err := db.RelaySlotName(ctx, relay)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := relay.Exec(ctx, "SELECT pg_create_logical_replication_slot($1, 'pgoutput')", slot); err != nil {
		t.Fatal(err)
	}
	// An event the relay has not confirmed: its day stays, and is writable
	// again afterwards.
	if err := insert("2026-01-02"); err != nil {
		t.Fatal(err)
	}
	if dropped, err := db.DropPartitions(ctx, ownerDSN, before, 300*time.Millisecond); !errors.Is(err, db.ErrNotPublished) || len(dropped) != 0 || partitions() != all {
		t.Fatalf("with the relay behind: dropped %v, %v", dropped, err)
	}
	if err := insert("2026-01-02"); err != nil {
		t.Fatalf("the old day after a refused drop: %v", err)
	}
	// The relay catches up while the drop waits for it.
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			case <-time.After(50 * time.Millisecond):
				_, _ = relay.Exec(ctx, "SELECT pg_replication_slot_advance($1, pg_current_wal_flush_lsn())", slot)
			}
		}
	}()
	dropped, err := db.DropPartitions(ctx, ownerDSN, before, 10*time.Second)
	close(done)
	<-stopped
	if want := []string{"outbox_20260101", "outbox_20260102", "outbox_20260103"}; err != nil || !slices.Equal(dropped, want) || partitions() != all-3 {
		t.Fatalf("with the relay caught up: dropped %v, %v, want %v", dropped, err, want)
	}
	if err := insert("2026-01-04"); err != nil {
		t.Errorf("the day of the cut: %v", err)
	}
	if err := insert("2026-01-03"); err == nil {
		t.Error("a dropped day takes an event")
	}
	// Nothing old is left: nothing to do, whatever the relay does.
	if dropped, err := db.DropPartitions(ctx, ownerDSN, before, 0); err != nil || len(dropped) != 0 {
		t.Errorf("a second run: dropped %v, %v", dropped, err)
	}
}

// A tenant from before the entity registry: migration 00016 gives it the
// entity MAIN with what its number range says, and its product the entity
// of the product's first version.
func TestEntitiesMigration(t *testing.T) {
	ctx := context.Background()
	migrate := func(database string, to int64) error {
		conn, err := sql.Open("pgx", coretest.DSN(database, "core_owner"))
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close() }()
		provider, err := goose.NewProvider(goose.DialectPostgres, conn, db.Migrations())
		if err != nil {
			return err
		}
		_, err = provider.UpTo(ctx, to)
		return err
	}
	const (
		ranged, bare    = "00000000-0000-7000-8000-000000000001", "00000000-0000-7000-8000-000000000002"
		entity, product = "00000000-0000-7000-8000-00000000000e", "00000000-0000-7000-8000-00000000000f"
	)
	database := testdb.New(t, testdb.Template{
		Name: "core-before-entities", Key: "00015", Owner: "core_owner",
		Build: func(ctx context.Context, database string) error {
			if err := migrate(database, 15); err != nil {
				return err
			}
			owner, err := pgx.Connect(ctx, coretest.DSN(database, "core_owner"))
			if err != nil {
				return err
			}
			defer func() { _ = owner.Close(ctx) }()
			for _, tenantID := range []string{ranged, bare} {
				for _, statement := range []string{
					`SELECT set_config('cbs.tenant_id', $1, false)`,
					`INSERT INTO tenants VALUES ($1, 'active')`,
					`INSERT INTO products VALUES ($1, '` + product + `', 'current_account', 'current_account')`,
					`INSERT INTO product_versions (tenant_id, product_id, version, asset_id, entity_id, created_at)
					 VALUES ($1, '` + product + `', 1, '` + product + `', '` + entity + `', now())`,
				} {
					if _, err := owner.Exec(ctx, statement, tenantID); err != nil {
						return err
					}
				}
			}
			_, err = owner.Exec(ctx, `SELECT set_config('cbs.tenant_id', $1, false)`, ranged)
			if err == nil {
				_, err = owner.Exec(ctx, `INSERT INTO number_ranges VALUES ($1, $2, 'AT', '99999', 11)`, ranged, entity)
			}
			return err
		},
	})
	if err := migrate(database, 16); err != nil {
		t.Fatal(err)
	}
	type row struct {
		Code, EntityID, Status, ProductEntity string
		Name, Country, Currency, BankCode     *string
		Digits                                *int32
	}
	app := tenant.Router{Default: testdb.Pool(t, coretest.DSN(database, "core_app"))}
	for tenantID, ranged := range map[string]bool{ranged: true, bare: false} {
		parsed, err := id.Parse(tenantID)
		if err != nil {
			t.Fatal(err)
		}
		var got []row
		err = app.InTx(tenant.With(ctx, parsed), func(tx pgx.Tx) (err error) {
			rows, _ := tx.Query(ctx, `SELECT e.code, e.entity_id::text, e.status, p.entity_id::text, e.name, e.country, e.functional_currency, e.bank_code, e.account_digits
				FROM entities e JOIN products p USING (tenant_id)`)
			got, err = pgx.CollectRows(rows, pgx.RowToStructByPos[row])
			return err
		})
		if err != nil || len(got) != 1 {
			t.Fatalf("tenant %s: %v, %v", tenantID, got, err)
		}
		g := got[0]
		if g.Code != "MAIN" || g.EntityID != entity || g.Status != "active" || g.ProductEntity != entity || g.Name != nil || g.Currency != nil {
			t.Errorf("tenant %s: %+v", tenantID, g)
		}
		if ranged != (g.Country != nil && *g.Country == "AT" && g.BankCode != nil && *g.BankCode == "99999" && g.Digits != nil && *g.Digits == 11) ||
			!ranged && (g.Country != nil || g.BankCode != nil || g.Digits != nil) {
			t.Errorf("tenant %s: the number range on the entity: %+v", tenantID, g)
		}
	}
}
