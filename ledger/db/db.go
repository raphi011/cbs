// Package db holds the Ledger's schema: the migrations and the partition
// maintenance. Both run with the ledger_owner role.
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

// PartitionedTables are range-partitioned by month on a timestamp column.
var PartitionedTables = []string{"transactions", "postings", "hold_events"}

// MonthsAhead is how many months after the current one `ledger maintain`
// keeps partitions for. A missing partition fails every posting.
const MonthsAhead = 6

// PartitionName returns the name of a table's partition for the month of t.
func PartitionName(table string, t time.Time) string {
	t = t.UTC()
	return fmt.Sprintf("%s_y%04dm%02d", table, t.Year(), int(t.Month()))
}

// EnsurePartitions creates the monthly partitions of every partitioned table
// for the months of from through to, both included. Existing ones are kept.
// Months are UTC calendar months.
func EnsurePartitions(ctx context.Context, owner *pgx.Conn, from, to time.Time) error {
	from, to = from.UTC(), to.UTC()
	const bound = "2006-01-02 15:04:05+00"
	for m := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.UTC); !m.After(to); m = m.AddDate(0, 1, 0) {
		for _, table := range PartitionedTables {
			name := PartitionName(table, m)
			_, err := owner.Exec(ctx, fmt.Sprintf(
				"CREATE TABLE IF NOT EXISTS %s PARTITION OF %s FOR VALUES FROM ('%s') TO ('%s')",
				pgx.Identifier{name}.Sanitize(), pgx.Identifier{table}.Sanitize(),
				m.Format(bound), m.AddDate(0, 1, 0).Format(bound)))
			if err != nil {
				return fmt.Errorf("create partition %s: %w", name, err)
			}
		}
	}
	return nil
}
