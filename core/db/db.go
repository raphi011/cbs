// Package db holds the schema of Core. The migrations run with the core_owner role.
package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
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

// DaysKept is how many days before today `core maintain` keeps partitions of
// the outbox for. Nothing reads them: the relay reads the log. They are what
// is left to look at, and to publish from by hand if a slot is lost.
const DaysKept = 7

// RelaySlotName returns the name of the replication slot of the relay that
// publishes the outbox of the connection's database: "core_relay_" and the
// oid of the database, as the relay names it. A slot's name is unique in
// the server, and the databases of dev and of the tests share one.
func RelaySlotName(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (name string, err error) {
	err = db.QueryRow(ctx, "SELECT 'core_relay_' || oid FROM pg_database WHERE datname = current_database()").Scan(&name)
	return name, err
}

// ErrNotPublished says that old partitions stay because the relay has not
// confirmed their events: it has no slot yet, or it is behind.
var ErrNotPublished = errors.New("the relay has not confirmed the outbox's old partitions")

// DropPartitions drops the outbox's partitions of the days before the day
// of before, whole, once the relay has confirmed a position of the log that
// is after every event in them. It waits that long for the relay and
// returns the partitions it dropped. It locks the partitions first, so
// nothing more is written to them, and commits a transaction of its own to
// make the log durable up to there.
//
// Without the slot, or with the relay behind, the partitions stay
// (ErrNotPublished), and core maintain warns and still succeeds: the
// relay's lag is the signal, not the deploy. The relay never reads the
// table, so a drop loses nothing it has yet to publish; the days are kept
// for looking at, and for publishing by hand should a slot be lost.
func DropPartitions(ctx context.Context, ownerDSN string, before time.Time, wait time.Duration) (dropped []string, err error) {
	owner, err := pgx.Connect(ctx, ownerDSN)
	if err != nil {
		return nil, err
	}
	defer owner.Close(ctx)
	rows, _ := owner.Query(ctx, `SELECT c.relname::text FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		WHERE i.inhparent = 'outbox'::regclass AND c.relname < $1 ORDER BY 1`, "outbox_"+before.UTC().Format("20060102"))
	old, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(old) == 0 {
		return nil, err
	}
	slot, err := RelaySlotName(ctx, owner)
	if err != nil {
		return nil, err
	}
	var exists bool
	if err := owner.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_replication_slots WHERE slot_name = $1)", slot).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: no slot %s", ErrNotPublished, slot)
	}

	// Locked first, so that nothing is written to them from here on, and a
	// transaction that has written to one is over.
	if _, err := owner.Exec(ctx, "SET lock_timeout = '5s'"); err != nil {
		return nil, err
	}
	tx, err := owner.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, name := range old {
		if _, err := tx.Exec(ctx, "LOCK TABLE "+pgx.Identifier{name}.Sanitize()+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			return nil, fmt.Errorf("lock partition %s: %w", name, err)
		}
	}
	// The end of the log now is after every event in them. A commit of its
	// own makes the log durable up to here, so the relay can read that far
	// on a database where nothing else happens.
	other, err := pgx.Connect(ctx, ownerDSN)
	if err != nil {
		return nil, err
	}
	defer other.Close(ctx)
	var mark string
	if _, err := other.Exec(ctx, "SELECT pg_current_xact_id()"); err != nil {
		return nil, err
	}
	if err := other.QueryRow(ctx, "SELECT pg_current_wal_flush_lsn()::text").Scan(&mark); err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(wait); ; time.Sleep(100 * time.Millisecond) {
		var confirmed bool
		err := other.QueryRow(ctx, "SELECT coalesce(confirmed_flush_lsn >= $1::pg_lsn, false) FROM pg_replication_slots WHERE slot_name = $2", mark, slot).Scan(&confirmed)
		if err != nil {
			return nil, err
		}
		if confirmed {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: slot %s is behind %s", ErrNotPublished, slot, mark)
		}
	}
	for _, name := range old {
		if _, err := tx.Exec(ctx, "DROP TABLE "+pgx.Identifier{name}.Sanitize()); err != nil {
			return nil, fmt.Errorf("drop partition %s: %w", name, err)
		}
	}
	return old, tx.Commit(ctx)
}
