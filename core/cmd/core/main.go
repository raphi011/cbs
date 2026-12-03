// Command core is the Core service binary.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/core/db"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/telemetry"
)

const usage = `usage: core <command>

  serve      serve the API and recover pending intents. Flags, each with an
             environment variable as its default:
               -addr        CORE_ADDR        listen address, loopback only (127.0.0.1:8081)
               -ledger-url  CORE_LEDGER_URL  base URL of the Ledger (http://127.0.0.1:8080)
             Secrets come from the environment only:
               CORE_APP_DSN  connection string for core_app
             Telemetry is exported when OTEL_EXPORTER_OTLP_ENDPOINT is set.

  maintain   apply migrations. Run at deploy.
             Needs CORE_OWNER_DSN, a connection string for core_owner.

  admin bootstrap-tenant <tenant id>
             give a tenant of the Ledger its reference data: calendar, asset
             EUR, entity, cash clearing account, the current account product
             and the posting rules of deposits and withdrawals.
             Needs CORE_OWNER_DSN and CORE_APP_DSN; takes -ledger-url.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "core:", err)
		os.Exit(1)
	}
}

func env(name string) (string, error) {
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("%s is not set", name)
	}
	return v, nil
}

func run(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("core", flag.ContinueOnError)
	addr := flags.String("addr", cmp.Or(os.Getenv("CORE_ADDR"), "127.0.0.1:8081"), "listen address, loopback only")
	ledgerURL := flags.String("ledger-url", cmp.Or(os.Getenv("CORE_LEDGER_URL"), "http://127.0.0.1:8080"), "base URL of the Ledger")
	switch {
	case len(args) >= 1 && args[0] == "serve":
		if err := flags.Parse(args[1:]); err != nil || flags.NArg() > 0 {
			return cmp.Or(err, fmt.Errorf("serve: unexpected argument %q", flags.Arg(0)))
		}
		dsn, err := env("CORE_APP_DSN")
		if err != nil {
			return err
		}
		shutdown, err := telemetry.Setup(ctx, "core", os.Stderr)
		if err != nil {
			return err
		}
		a, err := app.New(ctx, app.Config{DSN: dsn, Addr: *addr, LedgerURL: *ledgerURL})
		if err != nil {
			return err
		}
		slog.InfoContext(ctx, "serving", "addr", a.Addr())
		err = a.Run(ctx)
		flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return errors.Join(err, shutdown(flush))
	case len(args) == 1 && args[0] == "maintain":
		dsn, err := env("CORE_OWNER_DSN")
		if err != nil {
			return err
		}
		return db.Migrate(ctx, dsn)
	case len(args) >= 3 && args[0] == "admin" && args[1] == "bootstrap-tenant":
		if err := flags.Parse(args[2:]); err != nil || flags.NArg() != 1 {
			return cmp.Or(err, errors.New("bootstrap-tenant: want exactly one tenant id, after the flags"))
		}
		tenantID, err := id.Parse(flags.Arg(0))
		if err != nil || tenantID.IsZero() {
			return errors.New("bootstrap-tenant: not a tenant id")
		}
		ownerDSN, err := env("CORE_OWNER_DSN")
		if err != nil {
			return err
		}
		appDSN, err := env("CORE_APP_DSN")
		if err != nil {
			return err
		}
		return app.BootstrapTenant(ctx, app.Bootstrap{OwnerDSN: ownerDSN, AppDSN: appDSN, LedgerURL: *ledgerURL, TenantID: tenantID})
	}
	fmt.Fprint(os.Stderr, usage)
	return errors.New("unknown command")
}
