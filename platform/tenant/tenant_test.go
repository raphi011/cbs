package tenant_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
	"github.com/raphi011/cbs/platform/testdb"
)

var clk = clock.NewTest(time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC))

func TestContext(t *testing.T) {
	if _, ok := tenant.From(context.Background()); ok {
		t.Fatal("empty context has a tenant")
	}
	if _, ok := tenant.From(tenant.With(context.Background(), id.ID{})); ok {
		t.Fatal("the nil UUID counts as a tenant")
	}
	want := id.New(clk)
	if got, ok := tenant.From(tenant.With(context.Background(), want)); !ok || got != want {
		t.Fatalf("got %s, %v", got, ok)
	}
}

func TestHeaderResolver(t *testing.T) {
	want := id.New(clk)
	resolve := func(values ...string) (id.ID, error) {
		r, _ := http.NewRequest(http.MethodPost, "http://localhost/", nil)
		for _, v := range values {
			r.Header.Add(tenant.Header, v)
		}
		return tenant.HeaderResolver{}.Resolve(r)
	}
	if got, err := resolve(want.String()); err != nil || got != want {
		t.Fatalf("got %s, %v", got, err)
	}
	for _, bad := range [][]string{nil, {""}, {"x"}, {id.ID{}.String()}, {want.String(), want.String()}} {
		if got, err := resolve(bad...); err == nil {
			t.Errorf("Resolve(%q) = %s, want error", bad, got)
		}
	}
}

func TestRouterPool(t *testing.T) {
	def, dedicated := new(pgxpool.Pool), new(pgxpool.Pool)
	moved := id.New(clk)
	r := tenant.Router{Default: def, Dedicated: map[id.ID]*pgxpool.Pool{moved: dedicated}}
	if r.Pool(moved) != dedicated || r.Pool(id.New(clk)) != def {
		t.Fatal("wrong pool")
	}
}

func TestInTx(t *testing.T) {
	ctx := context.Background()
	name := testdb.New(t, testdb.Template{Name: "empty"})
	dsn := testdb.DSN(name, "", "")
	// InTx must not inherit the isolation level from the database's default.
	if _, err := testdb.Pool(t, dsn).Exec(ctx, "CREATE TABLE t (v text); ALTER DATABASE "+pgx.Identifier{name}.Sanitize()+" SET default_transaction_isolation = 'serializable'"); err != nil {
		t.Fatal(err)
	}
	pool := testdb.Pool(t, dsn) // connections opened from here on see the new default
	r := tenant.Router{Default: pool}
	const setting = "SELECT current_setting('cbs.tenant_id', true)"

	if err := r.InTx(ctx, func(pgx.Tx) error { t.Fatal("fn ran without a tenant"); return nil }); !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatalf("got %v, want ErrNoTenant", err)
	}

	a := id.New(clk)
	err := r.InTx(tenant.With(ctx, a), func(tx pgx.Tx) error {
		var got, level string
		if err := tx.QueryRow(ctx, setting).Scan(&got); err != nil {
			return err
		}
		if got != a.String() {
			t.Errorf("variable is %q, want %s", got, a)
		}
		if err := tx.QueryRow(ctx, "SHOW transaction_isolation").Scan(&level); err != nil {
			return err
		}
		if level != "read committed" {
			t.Errorf("isolation level %q", level)
		}
		_, err := tx.Exec(ctx, "INSERT INTO t VALUES ('committed')")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	boom := errors.New("boom")
	err = r.InTx(tenant.With(ctx, a), func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO t VALUES ('rolled back')"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("got %v, want boom", err)
	}
	var rows []string
	got, _ := pool.Query(ctx, "SELECT v FROM t")
	if rows, err = pgx.CollectRows(got, pgx.RowTo[string]); err != nil || len(rows) != 1 || rows[0] != "committed" {
		t.Fatalf("rows %q, %v", rows, err)
	}

	// The variable must not outlive the transaction on any pooled connection.
	conns := make([]*pgxpool.Conn, pool.Config().MaxConns)
	for i := range conns {
		if conns[i], err = pool.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
		defer conns[i].Release()
		var leaked *string
		if err := conns[i].QueryRow(ctx, setting).Scan(&leaked); err != nil {
			t.Fatal(err)
		}
		if leaked != nil && *leaked != "" {
			t.Fatalf("tenant %q leaked out of its transaction", *leaked)
		}
	}
}
