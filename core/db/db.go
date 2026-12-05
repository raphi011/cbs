// Package db holds the schema of Core. The migrations run with the core_owner role.
package db

import (
	"context"
	"database/sql"
	"embed"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver for goose
	"github.com/pressly/goose/v3"

	"github.com/raphi011/cbs/platform/daily"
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
// the outbox and of the idempotency keys for. A missing partition fails
// every command.
const DaysAhead = 90

// KeyTable is the idempotency store.
const KeyTable = "idempotency_keys"

// EnsurePartitions creates the daily partitions of the outbox and of the
// idempotency keys for the days from through to, both included. Existing
// ones are kept. Days are UTC days.
func EnsurePartitions(ctx context.Context, ownerDSN string, from, to time.Time) error {
	return daily.Ensure(ctx, ownerDSN, []string{"outbox", KeyTable}, from, to)
}

// DropKeyPartitions drops the days of the idempotency keys that ended at or
// before the given time, whole, and returns their names. The caller passes
// now less the idempotency window and its margin: no command that is still
// accepted looks for a key that old.
func DropKeyPartitions(ctx context.Context, ownerDSN string, before time.Time) (dropped []string, err error) {
	return daily.Drop(ctx, ownerDSN, KeyTable, before)
}

// DaysKept is how many days before today `core maintain` keeps partitions of
// the outbox for. Nothing reads them: the relay reads the log. They are what
// is left to look at, and to publish from by hand if a slot is lost.
const DaysKept = 7

// relaySlot is the prefix of the name of the relay's slot, as the relay
// names it.
const relaySlot = "core_relay"

// RelaySlotName returns the name of the replication slot of the relay that
// publishes the outbox of the connection's database.
func RelaySlotName(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (name string, err error) {
	return daily.SlotName(ctx, db, relaySlot)
}

// ErrNotPublished says that old partitions stay because the relay has not
// confirmed their events: it has no slot yet, or it is behind.
var ErrNotPublished = daily.ErrNotPublished

// DropPartitions drops the outbox's partitions of the days before the day
// of before, once the relay has confirmed them (daily.DropPublished).
// Without the slot, or with the relay behind, the partitions stay
// (ErrNotPublished), and core maintain warns and still succeeds: the
// relay's lag is the signal, not the deploy.
func DropPartitions(ctx context.Context, ownerDSN string, before time.Time, wait time.Duration) (dropped []string, err error) {
	return daily.DropPublished(ctx, ownerDSN, "outbox", relaySlot, before, wait)
}
