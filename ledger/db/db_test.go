package db_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/raphi011/cbs/ledger/db"
	"github.com/raphi011/cbs/ledger/ledgertest"
	"github.com/raphi011/cbs/platform/id"
)

var ctx = context.Background()

const (
	permissionDenied = "42501" // also the code of a row-level security violation
	noPartition      = "23514"
)

func sqlState(err error) string {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr.Code
	}
	return ""
}

func isRLSViolation(err error) bool {
	return sqlState(err) == permissionDenied && strings.Contains(err.Error(), "row-level security")
}

func isGrantDenied(err error) bool {
	return sqlState(err) == permissionDenied && strings.Contains(err.Error(), "permission denied")
}

// isNoTenant matches the two ways the policy fails without a tenant: the
// variable was never set on the connection (42704), or an earlier
// transaction on it set it and it reverted to the empty string (22P02).
func isNoTenant(err error) bool {
	return sqlState(err) == "42704" || sqlState(err) == "22P02"
}

var appendOnly = []string{"entities", "metadata_fields", "day_closes", "commands", "idempotency_keys", "transactions", "postings", "transaction_pii", "hold_events", "chain_roots"}

// sample inserts one row into every tenant table, parents first. $1 is the tenant.
var sample = []struct{ table, insert string }{
	{"calendars", `INSERT INTO calendars VALUES ($1, '00000000-0000-7000-8000-00000000000c', '2026-01-15')`},
	{"day_closes", `INSERT INTO day_closes VALUES ($1, '00000000-0000-7000-8000-00000000000c', '2026-01-14', '2026-01-15', '2026-01-15 12:00:00+00')`},
	{"assets", `INSERT INTO assets VALUES ($1, '00000000-0000-7000-8000-00000000000a', 'EUR', 'fiat', 2, '00000000-0000-7000-8000-00000000000c', 'active')`},
	{"entities", `INSERT INTO entities VALUES ($1, '00000000-0000-7000-8000-00000000000e', 'E1')`},
	{"metadata_fields", `INSERT INTO metadata_fields VALUES ($1, 'purpose', 'string', 'non_personal')`},
	{"accounts", `INSERT INTO accounts (tenant_id, account_id, entity_id, asset_id, normal_side, checked, status, created_at)
		VALUES ($1, '00000000-0000-7000-8000-0000000000ac', '00000000-0000-7000-8000-00000000000e', '00000000-0000-7000-8000-00000000000a', 'C', true, 'open', '2026-01-15 12:00:00+00')`},
	{"balances", `INSERT INTO balances (tenant_id, account_id) VALUES ($1, '00000000-0000-7000-8000-0000000000ac')`},
	{"commands", `INSERT INTO commands (tenant_id, command_id, idempotency_key, command_type, request_hash, outcome, transaction_id, response, actor, issued_at, received_at)
		VALUES ($1, '019bc186-de00-7000-8000-0000000000c0', 'key-1', 'PostTransaction', sha256('r'), 'accepted', '019bc186-de00-7000-8000-000000000071', '\x00', 'test',
		'2026-01-15 12:00:00+00', '2026-01-15 12:00:00+00')`},
	{"idempotency_keys", `INSERT INTO idempotency_keys VALUES ($1, 'key-1', '2026-01-15 12:00:00+00', '019bc186-de00-7000-8000-0000000000c0')`},
	{"transactions", `INSERT INTO transactions (tenant_id, transaction_id, idempotency_key, type_code, booked_at, hash_version, metadata_hash, header_hash, actor)
		VALUES ($1, '019bc186-de00-7000-8000-000000000071', 'key-1', 'TEST', '2026-01-15 12:00:00+00', 1, sha256('m'), sha256('h'), 'test')`},
	{"postings", `INSERT INTO postings VALUES ($1, '00000000-0000-7000-8000-0000000000ac', 1, '019bc186-de00-7000-8000-000000000071',
		'00000000-0000-7000-8000-00000000000e', '00000000-0000-7000-8000-00000000000a', 'C', 100, '2026-01-15 12:00:00+00', '2026-01-15', '2026-01-15', 100, 0, 0, 0, 0, 1, sha256('p'))`},
	{"transaction_pii", `INSERT INTO transaction_pii VALUES ($1, '019bc186-de00-7000-8000-000000000071', 'name', 'Ada', '\x00000000000000000000000000000000')`},
	{"hold_events", `INSERT INTO hold_events (tenant_id, hold_id, event_seq, event, account_id, entity_id, asset_id, hold_kind, amount_after,
		account_seq, booked_after, pending_debit_after, reserved_after, pending_credit_after, credit_limit_after, actor, occurred_at)
		VALUES ($1, '00000000-0000-7000-8000-000000000040', 1, 'created', '00000000-0000-7000-8000-0000000000ac', '00000000-0000-7000-8000-00000000000e',
		'00000000-0000-7000-8000-00000000000a', 'earmark', 10, 1, 100, 0, 10, 0, 0, 'test', '2026-01-15 12:00:00+00')`},
	{"open_holds", `INSERT INTO open_holds (tenant_id, hold_id, account_id, hold_kind, amount, last_event_seq)
		VALUES ($1, '00000000-0000-7000-8000-000000000040', '00000000-0000-7000-8000-0000000000ac', 'earmark', 10, 1)`},
	{"chain_roots", `INSERT INTO chain_roots VALUES ($1, '00000000-0000-7000-8000-000000000050', '2026-01-15 12:00:00+00', sha256('c'), '\x01', 'key-1')`},
}

func insertSample(t *testing.T, d *ledgertest.DB, tenantID id.ID) {
	t.Helper()
	for _, s := range sample {
		if _, err := ledgertest.Exec(d.App, tenantID, s.insert, tenantID); err != nil {
			t.Fatalf("insert into %s as ledger_app: %v", s.table, err)
		}
	}
}

func column[T any](t *testing.T, pool *pgxpool.Pool, sql string, args ...any) []T {
	t.Helper()
	rows, _ := pool.Query(ctx, sql, args...)
	out, err := pgx.CollectRows(rows, pgx.RowTo[T])
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return out
}

// tenantTables lists every table that must be tenant-scoped: all but the
// tenant list, goose's bookkeeping and the partitions.
func tenantTables(t *testing.T, d *ledgertest.DB) []string {
	t.Helper()
	return column[string](t, d.Owner, `
		SELECT relname FROM pg_class
		WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p') AND NOT relispartition
		  AND relname NOT IN ('tenants', 'goose_db_version')
		ORDER BY relname`)
}

func TestSchemaRules(t *testing.T) {
	d := ledgertest.New(t)
	tables := tenantTables(t, d)

	var sampled []string
	for _, s := range sample {
		sampled = append(sampled, s.table)
	}
	slices.Sort(sampled)
	if !slices.Equal(tables, sampled) {
		t.Fatalf("the sample rows of this test must cover every tenant table\nschema: %v\nsample: %v", tables, sampled)
	}

	if got := column[string](t, d.Owner, `
		SELECT relname FROM pg_class
		WHERE relname = ANY($1) AND relnamespace = 'public'::regnamespace AND NOT (relrowsecurity AND relforcerowsecurity)`, tables); len(got) != 0 {
		t.Errorf("row-level security not enabled and forced on %v", got)
	}
	if got := column[string](t, d.Owner, `
		SELECT c.relname FROM pg_class c
		WHERE c.relname = ANY($1) AND c.relnamespace = 'public'::regnamespace AND NOT EXISTS (
			SELECT FROM pg_policy p WHERE p.polrelid = c.oid AND p.polcmd = '*' AND p.polpermissive
			  AND pg_get_expr(p.polqual, p.polrelid) = '(tenant_id = (current_setting(''cbs.tenant_id''::text))::uuid)'
			  AND p.polwithcheck IS NULL AND p.polroles = '{0}')`, tables); len(got) != 0 {
		t.Errorf("tenant policy missing or different on %v", got)
	}
	if got := column[string](t, d.Owner, `
		SELECT c.relname FROM pg_class c
		WHERE c.relname = ANY($1) AND c.relnamespace = 'public'::regnamespace AND NOT EXISTS (
			SELECT FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum = 1 AND a.attname = 'tenant_id' AND a.atttypid = 'uuid'::regtype)`, tables); len(got) != 0 {
		t.Errorf("first column is not tenant_id uuid on %v", got)
	}
	// Every index, primary keys included, on parents and partitions.
	if got := column[string](t, d.Owner, `
		SELECT i.indexrelid::regclass::text FROM pg_index i
		JOIN pg_class c ON c.oid = i.indrelid
		WHERE c.relnamespace = 'public'::regnamespace AND c.relname NOT IN ('tenants', 'goose_db_version')
		  AND NOT EXISTS (SELECT FROM pg_attribute a WHERE a.attrelid = i.indrelid AND a.attnum = i.indkey[0] AND a.attname = 'tenant_id')`); len(got) != 0 {
		t.Errorf("indexes that do not lead with tenant_id: %v", got)
	}
	if got := column[string](t, d.Owner, `
		SELECT c.relname FROM pg_class c
		WHERE c.relname = ANY($1) AND c.relnamespace = 'public'::regnamespace
		  AND NOT EXISTS (SELECT FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary)`, tables); len(got) != 0 {
		t.Errorf("no primary key on %v", got)
	}
	if got := column[string](t, d.Owner, `SELECT rolname FROM pg_roles WHERE rolname LIKE 'ledger\_%' AND (rolsuper OR rolbypassrls)`); len(got) != 0 {
		t.Errorf("roles that bypass row-level security: %v", got)
	}
	if got := column[string](t, d.Owner, `SELECT rolname FROM pg_roles WHERE rolname LIKE 'ledger\_%' AND rolreplication`); !slices.Equal(got, []string{"ledger_relay"}) {
		t.Errorf("roles with REPLICATION: %v, want only ledger_relay", got)
	}
}

// The complete list of table and column grants to anyone but the owner, on
// parents and partitions. The statements tried in TestAppendOnlyGrants cannot
// see a grant they do not try, such as UPDATE on one column of postings.
func TestGrants(t *testing.T) {
	d := ledgertest.New(t)
	var want []string
	grant := func(role, privileges string, objects ...string) {
		for _, o := range objects {
			want = append(want, role+" "+o+" "+privileges)
		}
	}
	grant("ledger_app", "SELECT", "tenants")
	grant("ledger_app", "INSERT,SELECT,UPDATE", "calendars", "accounts", "balances")
	grant("ledger_app", "INSERT,SELECT", "assets") // the scale never changes (C159)
	grant("ledger_app", "UPDATE", "assets.status")
	grant("ledger_app", "DELETE,INSERT,SELECT,UPDATE", "open_holds")
	grant("ledger_app", "INSERT,SELECT", appendOnly...)
	grant("ledger_redaction", "DELETE", "transaction_pii")
	grant("ledger_redaction", "SELECT", "transaction_pii.tenant_id", "transaction_pii.transaction_id", "transaction_pii.field")
	grant("ledger_relay", "SELECT", "transactions", "postings", "hold_events", "commands", "transaction_pii")
	slices.Sort(want)

	got := column[string](t, d.Owner, `
		SELECT format('%s %s %s', coalesce(r.rolname, 'PUBLIC'), g.object, string_agg(g.privilege_type, ',' ORDER BY g.privilege_type))
		FROM (
			SELECT c.relowner, c.relname::text AS object, a.grantee, a.privilege_type
			FROM pg_class c, aclexplode(c.relacl) a
			WHERE c.relnamespace = 'public'::regnamespace
			UNION ALL
			SELECT c.relowner, c.relname || '.' || att.attname, a.grantee, a.privilege_type
			FROM pg_class c JOIN pg_attribute att ON att.attrelid = c.oid, aclexplode(att.attacl) a
			WHERE c.relnamespace = 'public'::regnamespace
		) g LEFT JOIN pg_roles r ON r.oid = g.grantee
		WHERE g.grantee <> g.relowner
		GROUP BY r.rolname, g.object ORDER BY 1`)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("grants\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
}

// P3, the grants half: the service role cannot change or remove an append-only row.
func TestAppendOnlyGrants(t *testing.T) {
	d := ledgertest.New(t)
	tenantID := d.NewTenant(t)
	insertSample(t, d, tenantID)

	denied := func(pool *pgxpool.Pool, role, sql string) {
		t.Helper()
		if _, err := ledgertest.Exec(pool, tenantID, sql); !isGrantDenied(err) {
			t.Errorf("%s: %s: got %v, want permission denied", role, sql, err)
		}
	}
	for _, table := range appendOnly {
		denied(d.App, "ledger_app", "UPDATE "+table+" SET tenant_id = tenant_id")
		denied(d.App, "ledger_app", "DELETE FROM "+table)
		denied(d.App, "ledger_app", "TRUNCATE "+table)
		if rows, err := ledgertest.Exec(d.App, tenantID, "SELECT FROM "+table); err != nil || rows != 1 {
			t.Errorf("ledger_app reads %d rows of %s, %v; want the one it inserted", rows, table, err)
		}
	}
	// Partitions have no grants of their own.
	for _, table := range db.PartitionedTables {
		partition := db.PartitionName(table, ledgertest.Epoch)
		for _, sql := range []string{"SELECT FROM ", "UPDATE %s SET tenant_id = tenant_id", "DELETE FROM ", "TRUNCATE "} {
			if strings.Contains(sql, "%s") {
				sql = strings.Replace(sql, "%s", partition, 1)
			} else {
				sql += partition
			}
			denied(d.App, "ledger_app", sql)
		}
	}
	for _, sql := range []string{"DELETE FROM tenants", "UPDATE tenants SET status = 'suspended'", "INSERT INTO tenants VALUES (gen_random_uuid(), 'active')", "TRUNCATE balances", "DELETE FROM balances", "DELETE FROM accounts"} {
		denied(d.App, "ledger_app", sql)
	}

	// The redaction role deletes personal data and does nothing else.
	for _, sql := range []string{"SELECT value FROM transaction_pii", "SELECT salt FROM transaction_pii", "SELECT * FROM transaction_pii", "UPDATE transaction_pii SET field = field", "TRUNCATE transaction_pii", "INSERT INTO transaction_pii SELECT * FROM transaction_pii"} {
		denied(d.Redaction, "ledger_redaction", sql)
	}
	for _, s := range sample {
		if s.table != "transaction_pii" {
			denied(d.Redaction, "ledger_redaction", "SELECT FROM "+s.table)
			denied(d.Redaction, "ledger_redaction", "DELETE FROM "+s.table)
		}
	}
	rows, err := ledgertest.Exec(d.Redaction, tenantID, "DELETE FROM transaction_pii WHERE transaction_id = '019bc186-de00-7000-8000-000000000071' AND field = 'name'")
	if err != nil || rows != 1 {
		t.Errorf("ledger_redaction deleted %d rows, %v; want 1", rows, err)
	}
}

// P8.
func TestTenantIsolation(t *testing.T) {
	d := ledgertest.New(t)
	a, b := d.NewTenant(t), d.NewTenant(t)
	insertSample(t, d, a)
	tables := tenantTables(t, d)
	mutable := slices.DeleteFunc(slices.Clone(tables), func(table string) bool { return slices.Contains(appendOnly, table) })

	// With tenant B set: no row of A is read, changed or deleted, and no row can be written for A.
	for _, table := range tables {
		if rows, err := ledgertest.Exec(d.App, b, "SELECT FROM "+table); err != nil || rows != 0 {
			t.Errorf("tenant B reads %d rows of %s, %v", rows, table, err)
		}
	}
	// Of an asset the role may update the status alone (C159), so its tenant
	// cannot be set at all: the grant refuses what the policy would.
	mutable = slices.DeleteFunc(mutable, func(table string) bool { return table == "assets" })
	for _, table := range mutable {
		if rows, err := ledgertest.Exec(d.App, b, "UPDATE "+table+" SET tenant_id = $1", b); err != nil || rows != 0 {
			t.Errorf("tenant B updated %d rows of %s, %v", rows, table, err)
		}
	}
	if rows, err := ledgertest.Exec(d.App, b, "UPDATE assets SET status = 'delisted'"); err != nil || rows != 0 {
		t.Errorf("tenant B updated %d rows of assets, %v", rows, err)
	}
	if _, err := ledgertest.Exec(d.App, a, "UPDATE assets SET tenant_id = $1", b); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("tenant A moving an asset to B: %v", err)
	}
	if rows, err := ledgertest.Exec(d.App, b, "DELETE FROM open_holds"); err != nil || rows != 0 {
		t.Errorf("tenant B deleted %d open holds, %v", rows, err)
	}
	if rows, err := ledgertest.Exec(d.Redaction, b, "DELETE FROM transaction_pii"); err != nil || rows != 0 {
		t.Errorf("redaction for tenant B deleted %d rows, %v", rows, err)
	}
	for _, s := range sample {
		if _, err := ledgertest.Exec(d.App, b, s.insert, a); !isRLSViolation(err) {
			t.Errorf("tenant B inserting a row of A into %s: got %v, want a row-level security violation", s.table, err)
		}
	}
	for _, table := range mutable {
		if _, err := ledgertest.Exec(d.App, a, "UPDATE "+table+" SET tenant_id = $1", b); !isRLSViolation(err) {
			t.Errorf("tenant A moving a row of %s to B: got %v, want a row-level security violation", table, err)
		}
	}
	// A still has exactly its rows.
	for _, table := range tables {
		if rows, err := ledgertest.Exec(d.App, a, "SELECT FROM "+table); err != nil || rows != 1 {
			t.Errorf("tenant A reads %d rows of %s, %v", rows, table, err)
		}
	}
	insertSample(t, d, b) // the same ids under another tenant do not collide

	// With no tenant set every statement fails, for the owner too. The
	// policy is evaluated per row, so this needs the rows inserted above:
	// on an empty table a read returns nothing without an error.
	for name, pool := range map[string]*pgxpool.Pool{"ledger_app": d.App, "ledger_owner": d.Owner} {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		if _, err := conn.Exec(ctx, "RESET cbs.tenant_id"); err != nil {
			t.Fatal(err)
		}
		// Twice: on a connection that never had a tenant, and after a transaction that had one.
		for _, state := range []string{"never set", "set by an earlier transaction"} {
			for _, table := range tables {
				if _, err := conn.Exec(ctx, "SELECT FROM "+table); !isNoTenant(err) {
					t.Errorf("%s, tenant %s: SELECT FROM %s: got %v, want an error", name, state, table, err)
				}
				if _, err := conn.Exec(ctx, "UPDATE "+table+" SET tenant_id = tenant_id"); !isNoTenant(err) && (name != "ledger_app" || !isGrantDenied(err)) {
					t.Errorf("%s, tenant %s: UPDATE %s: got %v, want an error", name, state, table, err)
				}
			}
			for _, s := range sample {
				if _, err := conn.Exec(ctx, s.insert, id.New(d.Clock)); !isNoTenant(err) {
					t.Errorf("%s, tenant %s: insert into %s: got %v, want an error", name, state, s.table, err)
				}
			}
			if _, err := conn.Exec(ctx, "BEGIN; SELECT set_config('cbs.tenant_id', '"+a.String()+"', true); COMMIT"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestPartitions(t *testing.T) {
	d := ledgertest.New(t)
	tenantID := d.NewTenant(t)

	existing := column[string](t, d.Owner, "SELECT relname::text FROM pg_class WHERE relispartition AND relkind = 'r'")
	var want []string
	for _, table := range db.PartitionedTables {
		for m := 0; m <= ledgertest.Months; m++ {
			want = append(want, db.PartitionName(table, ledgertest.Epoch.AddDate(0, m, 0)))
		}
	}
	// The key store has a partition per day of those months, from the
	// epoch's day on.
	end := ledgertest.Epoch.AddDate(0, ledgertest.Months+1, -ledgertest.Epoch.Day()+1)
	for day := ledgertest.Epoch; day.Before(end); day = day.AddDate(0, 0, 1) {
		want = append(want, db.KeyPartitionName(day))
	}
	slices.Sort(existing)
	slices.Sort(want)
	if !slices.Equal(existing, want) {
		t.Fatalf("%d partitions, want %d: first %s, last %s", len(existing), len(want), existing[0], existing[len(existing)-1])
	}

	// Creating them again changes nothing.
	conn, err := d.Owner.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = db.EnsurePartitions(ctx, conn.Conn(), ledgertest.Epoch, ledgertest.Epoch.AddDate(0, ledgertest.Months, 0))
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}

	const insert = `INSERT INTO transactions (tenant_id, transaction_id, idempotency_key, type_code, booked_at, hash_version, metadata_hash, header_hash, actor)
		VALUES ($1, $2, 'k', 'TEST', $3, 1, sha256('m'), sha256('h'), 'test')`
	firstOfFeb := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	lastMonth := ledgertest.Epoch.AddDate(0, ledgertest.Months, 0)
	endOfRange := time.Date(lastMonth.Year(), lastMonth.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		bookedAt  time.Time
		partition string
	}{
		{ledgertest.Epoch, "transactions_y2026m01"},
		{firstOfFeb.Add(-time.Microsecond), "transactions_y2026m01"},
		{firstOfFeb, "transactions_y2026m02"},
		// A month boundary is a UTC boundary, whatever the zone of the value.
		{time.Date(2026, 3, 1, 0, 30, 0, 0, time.FixedZone("CET", 3600)), "transactions_y2026m02"},
		{endOfRange.Add(-time.Microsecond), db.PartitionName("transactions", lastMonth)},
	} {
		txID := id.NewAt(c.bookedAt)
		if _, err := ledgertest.Exec(d.App, tenantID, insert, tenantID, txID, c.bookedAt); err != nil {
			t.Errorf("insert at %v: %v", c.bookedAt, err)
			continue
		}
		var got string
		err := pgx.BeginFunc(ctx, d.Owner, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT set_config('cbs.tenant_id', $1, true)", tenantID.String()); err != nil {
				return err
			}
			return tx.QueryRow(ctx, "SELECT tableoid::regclass::text FROM transactions WHERE transaction_id = $1", txID).Scan(&got)
		})
		if err != nil || got != c.partition {
			t.Errorf("row booked at %v is in %q, %v; want %s", c.bookedAt, got, err, c.partition)
		}
	}
	for _, outside := range []time.Time{endOfRange, time.Date(2025, 12, 31, 23, 59, 59, 999999000, time.UTC)} {
		if _, err := ledgertest.Exec(d.App, tenantID, insert, tenantID, id.NewAt(outside), outside); sqlState(err) != noPartition {
			t.Errorf("insert at %v: got %v, want no partition found", outside, err)
		}
	}
}

func TestPublication(t *testing.T) {
	d := ledgertest.New(t)
	var ins, upd, del, trunc, viaRoot, allTables bool
	err := d.Owner.QueryRow(ctx, "SELECT pubinsert, pubupdate, pubdelete, pubtruncate, pubviaroot, puballtables FROM pg_publication WHERE pubname = 'ledger_events'").
		Scan(&ins, &upd, &del, &trunc, &viaRoot, &allTables)
	// Inserts only: every published table is append-only.
	if err != nil || !ins || upd || del || trunc || !viaRoot || allTables {
		t.Fatalf("publication options: insert=%v update=%v delete=%v truncate=%v via_root=%v all_tables=%v, %v", ins, upd, del, trunc, viaRoot, allTables, err)
	}
	published := column[string](t, d.Owner, "SELECT tablename::text FROM pg_publication_tables WHERE pubname = 'ledger_events' ORDER BY 1")
	want := []string{"commands", "hold_events", "postings", "transaction_pii", "transactions"}
	if !slices.Equal(published, want) {
		t.Fatalf("published tables %v, want %v", published, want)
	}
	// The contract (ch. 5): these columns and no other. The relay names the
	// ones it reads (gateway/internal/relay, ledgerColumns) and refuses a
	// table that lacks one. What must never be listed: a hash, a salt, a
	// stored response, the mutable balances table.
	columns := map[string]string{
		"commands":        "tenant_id idempotency_key command_type outcome rejection_reason account_id entity_id actor correlation_id causation_id traceparent received_at",
		"hold_events":     "tenant_id hold_id event_seq event account_id entity_id asset_id hold_kind amount_after account_seq booked_after pending_debit_after reserved_after pending_credit_after credit_limit_after expires_at rank reason external_ref transaction_id actor correlation_id causation_id traceparent occurred_at",
		"postings":        "tenant_id account_id seq transaction_id entity_id asset_id direction amount business_date value_date balance_after pending_debit_after reserved_after pending_credit_after credit_limit_after",
		"transaction_pii": "tenant_id transaction_id field value",
		"transactions":    "tenant_id transaction_id type_code reverses_transaction_id hold_id booked_at metadata correlation_id causation_id traceparent actor",
	}
	for _, table := range want {
		got := column[string](t, d.Owner, "SELECT array_to_string(attnames, ' ') FROM pg_publication_tables WHERE pubname = 'ledger_events' AND tablename = '"+table+"'")
		wantCols, gotCols := strings.Fields(columns[table]), strings.Fields(got[0])
		slices.Sort(wantCols)
		slices.Sort(gotCols)
		if !slices.Equal(gotCols, wantCols) {
			t.Errorf("published columns of %s:\n got %v\nwant %v", table, gotCols, wantCols)
		}
	}
	// The relay role reads the published tables and nothing else.
	readable := column[string](t, d.Owner, `
		SELECT relname::text FROM pg_class
		WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p') AND has_table_privilege('ledger_relay', oid, 'SELECT')
		ORDER BY 1`)
	if !slices.Equal(readable, want) {
		t.Fatalf("ledger_relay may read %v, want %v", readable, want)
	}
	if got := column[string](t, d.Owner, `
		SELECT relname::text FROM pg_class
		WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'p')
		  AND has_table_privilege('ledger_relay', oid, 'INSERT, UPDATE, DELETE, TRUNCATE')`); len(got) != 0 {
		t.Fatalf("ledger_relay may write %v", got)
	}
}
