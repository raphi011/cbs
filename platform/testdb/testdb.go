// Package testdb gives each test its own database, copied from a template
// that is built once. It needs the Postgres from `make up`.
package testdb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const defaultAdminDSN = "postgres://postgres:postgres@localhost:54329/postgres?sslmode=disable"

// adminDSN is a role that may create databases. Only this package uses it;
// tests run their statements as the service's own roles.
func adminDSN() string {
	if dsn := os.Getenv("CBS_TEST_ADMIN_DSN"); dsn != "" {
		return dsn
	}
	return defaultAdminDSN
}

// DSN returns a connection string for a database on the test server.
// With an empty user it connects as the admin role.
func DSN(database, user, password string) string {
	u, err := url.Parse(adminDSN())
	if err != nil {
		panic(fmt.Sprintf("testdb: CBS_TEST_ADMIN_DSN must be a postgres:// URL: %v", err))
	}
	u.Path = "/" + database
	if user != "" {
		u.User = url.UserPassword(user, password)
	}
	return u.String()
}

// Template describes the database every test database is copied from.
type Template struct {
	Name string // short name of the schema, such as "ledger"
	// Key must change whenever Build would produce a different database,
	// for example a hash of the migration files.
	Key   string
	Owner string // role that owns the databases; empty means the admin role
	// Build fills the new, empty database. It must close its connections
	// before it returns. Nil leaves the database empty.
	Build func(ctx context.Context, database string) error
}

// New creates a database for the test and drops it when the test ends.
// The template is built on first use; concurrent test processes wait for it.
func New(t testing.TB, tmpl Template) (database string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	admin, err := pgx.Connect(ctx, adminDSN())
	if err != nil {
		t.Fatalf("testdb: cannot connect to the test Postgres (run `make up`): %v", err)
	}
	defer admin.Close(context.Background())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("testdb: %s: %v", sql, err)
		}
	}

	sum := sha256.Sum256([]byte(tmpl.Key))
	template := fmt.Sprintf("tmpl_%s_%s", tmpl.Name, hex.EncodeToString(sum[:6]))
	owner := ""
	if tmpl.Owner != "" {
		owner = " OWNER " + pgx.Identifier{tmpl.Owner}.Sanitize()
	}

	exec("SELECT pg_advisory_lock(hashtextextended($1, 0))", template)
	var exists bool
	if err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_database WHERE datname = $1)", template).Scan(&exists); err != nil {
		t.Fatalf("testdb: %v", err)
	}
	if !exists {
		// Built under another name and renamed when complete, so a build
		// that died half way is never taken for a template.
		building := pgx.Identifier{template + "_building"}.Sanitize()
		exec("DROP DATABASE IF EXISTS " + building + " WITH (FORCE)")
		exec("CREATE DATABASE " + building + owner)
		if tmpl.Build != nil {
			if err := tmpl.Build(ctx, template+"_building"); err != nil {
				t.Fatalf("testdb: build template %s: %v", template, err)
			}
		}
		exec("ALTER DATABASE " + building + " RENAME TO " + pgx.Identifier{template}.Sanitize())
	}
	exec("SELECT pg_advisory_unlock(hashtextextended($1, 0))", template)

	database = fmt.Sprintf("t_%s_%s", tmpl.Name, rand.Text()[:12])
	quoted := pgx.Identifier{database}.Sanitize()
	exec("CREATE DATABASE " + quoted + " TEMPLATE " + pgx.Identifier{template}.Sanitize() + owner)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		admin, err := pgx.Connect(ctx, adminDSN())
		if err != nil {
			t.Errorf("testdb: drop %s: %v", database, err)
			return
		}
		defer admin.Close(context.Background())
		if _, err := admin.Exec(ctx, "DROP DATABASE "+quoted+" WITH (FORCE)"); err != nil {
			t.Errorf("testdb: drop %s: %v", database, err)
		}
	})
	return database
}

// Pool opens a small pool and closes it when the test ends, before the
// database is dropped.
func Pool(t testing.TB, dsn string) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("testdb: %v", err)
	}
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("testdb: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}
