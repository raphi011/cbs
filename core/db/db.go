// Package db holds the schema of Core. The migrations run with the core_owner role.
package db

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver for goose
	"github.com/pressly/goose/v3"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrations returns the goose SQL files.
func Migrations() fs.FS {
	sub, err := fs.Sub(migrations, "migrations")
	if err != nil {
		panic(err)
	}
	return sub
}

// Migrate applies all pending migrations.
func Migrate(ctx context.Context, ownerDSN string) error {
	conn, err := sql.Open("pgx", ownerDSN)
	if err != nil {
		return err
	}
	defer conn.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, conn, Migrations())
	if err != nil {
		return err
	}
	_, err = provider.Up(ctx)
	return err
}

// DaysAhead is how many days after today `core maintain` keeps partitions of
// the outbox for. A missing partition fails every command that has an event.
const DaysAhead = 90

// EnsurePartitions creates the daily partitions of the outbox for the days
// from through to, both included. Existing ones are kept. Days are UTC days.
func EnsurePartitions(ctx context.Context, ownerDSN string, from, to time.Time) error {
	owner, err := pgx.Connect(ctx, ownerDSN)
	if err != nil {
		return err
	}
	defer owner.Close(ctx)
	// Creating a partition locks the outbox against every command with an
	// event: fail instead of making them wait behind a long transaction.
	if _, err := owner.Exec(ctx, "SET lock_timeout = '5s'"); err != nil {
		return err
	}
	from, to = from.UTC(), to.UTC()
	const bound = "2006-01-02 15:04:05+00" // not the session's zone
	for d := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC); !d.After(to); d = d.AddDate(0, 0, 1) {
		name := "outbox_" + d.Format("20060102")
		var exists bool
		if err := owner.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", name).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue // without a lock on the outbox
		}
		_, err := owner.Exec(ctx, fmt.Sprintf("CREATE TABLE %s PARTITION OF outbox FOR VALUES FROM ('%s') TO ('%s')",
			name, d.Format(bound), d.AddDate(0, 0, 1).Format(bound)))
		if err != nil {
			return fmt.Errorf("create partition %s: %w", name, err)
		}
	}
	return nil
}
