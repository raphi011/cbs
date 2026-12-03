// Command ledger is the Ledger service binary.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5"

	"github.com/raphi011/cbs/ledger/db"
	"github.com/raphi011/cbs/platform/clock"
)

const usage = `usage: ledger <command>

  maintain   apply migrations and create the monthly partitions for the
             current month and the next 6. Run at deploy and daily.
             Needs LEDGER_OWNER_DSN, a connection string for ledger_owner.
`

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "ledger:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) != 1 || args[0] != "maintain" {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("unknown command")
	}
	dsn := os.Getenv("LEDGER_OWNER_DSN")
	if dsn == "" {
		return errors.New("LEDGER_OWNER_DSN is not set")
	}
	return maintain(ctx, dsn, clock.System{})
}

func maintain(ctx context.Context, ownerDSN string, c clock.Clock) error {
	if err := db.Migrate(ctx, ownerDSN); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	conn, err := pgx.Connect(ctx, ownerDSN)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	now := c.Now()
	return db.EnsurePartitions(ctx, conn, now, now.AddDate(0, db.MonthsAhead, 0))
}
