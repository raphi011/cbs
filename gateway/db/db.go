// Package db holds the schema of the Gateway. The migrations run with the
// gateway_owner role.
package db

import (
	"context"
	"database/sql"
	"embed"
	"io/fs"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver for goose
	"github.com/pressly/goose/v3"

	"github.com/raphi011/cbs/platform/daily"
)

// DaysAhead and DaysKept are how many days after and before today
// `gateway maintain` keeps partitions of the outbox for, as Core's.
const (
	DaysAhead = 90
	DaysKept  = 7
)

// EnsurePartitions creates the daily partitions of the outbox for the days
// from through to, both included. Existing ones are kept.
func EnsurePartitions(ctx context.Context, ownerDSN string, from, to time.Time) error {
	return daily.Ensure(ctx, ownerDSN, []string{"outbox"}, from, to)
}

// ErrNotPublished says that old partitions stay because the relay has not
// confirmed their events.
var ErrNotPublished = daily.ErrNotPublished

// DropPartitions drops the outbox's partitions of the days before the day
// of before, once the relay has confirmed them (daily.DropPublished). The
// slot's prefix is the relay's GatewaySlot.
func DropPartitions(ctx context.Context, ownerDSN string, before time.Time, wait time.Duration) ([]string, error) {
	return daily.DropPublished(ctx, ownerDSN, "outbox", "gateway_relay", before, wait)
}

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
