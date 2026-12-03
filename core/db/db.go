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
	from, to = from.UTC(), to.UTC()
	const bound = "2006-01-02 15:04:05+00" // not the session's zone
	for d := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC); !d.After(to); d = d.AddDate(0, 0, 1) {
		name := "outbox_" + d.Format("20060102")
		_, err := owner.Exec(ctx, fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s PARTITION OF outbox FOR VALUES FROM ('%s') TO ('%s')",
			name, d.Format(bound), d.AddDate(0, 0, 1).Format(bound)))
		if err != nil {
			return fmt.Errorf("create partition %s: %w", name, err)
		}
	}
	return nil
}
