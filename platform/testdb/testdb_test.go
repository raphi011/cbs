package testdb

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestNew(t *testing.T) {
	ctx := context.Background()
	var builds atomic.Int32
	tmpl := Template{
		Name: "testdb",
		Key:  "v1",
		Build: func(ctx context.Context, database string) error {
			builds.Add(1)
			conn, err := pgx.Connect(ctx, DSN(database, "", ""))
			if err != nil {
				return err
			}
			defer conn.Close(ctx)
			_, err = conn.Exec(ctx, "CREATE TABLE from_template (v int)")
			return err
		},
	}

	var first, second string
	t.Run("databases", func(t *testing.T) {
		first, second = New(t, tmpl), New(t, tmpl)
		if first == second {
			t.Fatal("two tests share a database")
		}
		a, b := Pool(t, DSN(first, "", "")), Pool(t, DSN(second, "", ""))
		if _, err := a.Exec(ctx, "INSERT INTO from_template VALUES (1)"); err != nil {
			t.Fatalf("template content missing: %v", err)
		}
		var n int
		if err := b.QueryRow(ctx, "SELECT count(*) FROM from_template").Scan(&n); err != nil || n != 0 {
			t.Fatalf("second database sees %d rows of the first, %v", n, err)
		}
	})
	if builds.Load() > 1 {
		t.Fatalf("template built %d times", builds.Load())
	}

	admin, err := pgx.Connect(ctx, adminDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	var left int
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM pg_database WHERE datname = ANY($1)", []string{first, second}).Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d test databases left after the test, %v", left, err)
	}
}
