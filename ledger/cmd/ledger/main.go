// Command ledger is the Ledger service binary.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/raphi011/cbs/ledger/app"
	"github.com/raphi011/cbs/ledger/db"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/idempotency"
	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/telemetry"
)

const usage = `usage: ledger <command>

  serve      serve the API and run the hold expiry worker, the root cuts and
             the invariant monitor. Flags, each with an environment variable
             as its default:
               -addr           LEDGER_ADDR           listen address (127.0.0.1:8080); loopback only without TLS
               -root-key-file  LEDGER_ROOT_KEY_FILE  file with the hex seed of the Ed25519 key that signs roots
               -root-dir       LEDGER_ROOT_DIR       directory the signed roots are written to
             With these three the listener takes only callers that have
             a certificate of the CA, and -allow is required:
               -tls-ca         LEDGER_TLS_CA         PEM file with the CA of the callers' certificates
               -tls-cert       LEDGER_TLS_CERT       PEM file with the Ledger's certificate
               -tls-key        LEDGER_TLS_KEY        PEM file with its key
               -allow          LEDGER_ALLOW          who may call what, by the certificate's common
                                                     name: core=OpenAccount,PostTransaction;ops=*
             Secrets come from the environment only:
               LEDGER_APP_DSN     connection string for ledger_app
               LEDGER_MONITOR_DSN connection string for ledger_app on the database
                                  the invariant monitor reads, a replica; optional
             Telemetry is exported when OTEL_EXPORTER_OTLP_ENDPOINT is set.

  maintain   apply migrations, create the partitions for the current month
             and the next 6, and drop the idempotency keys that are past
             the window and its margin. Run at deploy and daily.
             Needs LEDGER_OWNER_DSN, a connection string for ledger_owner.

  serve and maintain take the same two durations from the environment:
    LEDGER_IDEMPOTENCY_WINDOW  how long ago a command may have been issued (24h)
    LEDGER_IDEMPOTENCY_MARGIN  how much longer its key is kept (24h)

  admin create-tenant
             register a new tenant and print its id.
             Needs LEDGER_OWNER_DSN.

  admin check-invariants
             run one pass of the invariant monitor and fail if an invariant
             is broken. Reads LEDGER_MONITOR_DSN, or LEDGER_APP_DSN without it.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ledger:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	switch {
	case len(args) >= 1 && args[0] == "serve":
		return serve(ctx, args[1:])
	case len(args) == 1 && args[0] == "maintain":
		dsn, err := env("LEDGER_OWNER_DSN")
		if err != nil {
			return err
		}
		keys, err := idempotency.FromEnv("LEDGER")
		if err != nil {
			return err
		}
		return maintain(ctx, dsn, clock.System{}, keys.Kept())
	case len(args) == 2 && args[0] == "admin" && args[1] == "create-tenant":
		dsn, err := env("LEDGER_OWNER_DSN")
		if err != nil {
			return err
		}
		tenantID, err := app.CreateTenant(ctx, dsn, clock.System{})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, tenantID)
		return err
	case len(args) == 2 && args[0] == "admin" && args[1] == "check-invariants":
		dsn := os.Getenv("LEDGER_MONITOR_DSN")
		if dsn == "" {
			var err error
			if dsn, err = env("LEDGER_APP_DSN"); err != nil {
				return err
			}
		}
		return app.Check(ctx, dsn, clock.System{})
	}
	fmt.Fprint(os.Stderr, usage)
	return errors.New("unknown command")
}

func env(name string) (string, error) {
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("%s is not set", name)
	}
	return v, nil
}

func serve(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("ledger serve", flag.ContinueOnError)
	addr := flags.String("addr", cmp.Or(os.Getenv("LEDGER_ADDR"), "127.0.0.1:8080"), "listen address; loopback only without TLS")
	tlsCA := flags.String("tls-ca", os.Getenv("LEDGER_TLS_CA"), "PEM file with the CA of the callers' certificates")
	tlsCert := flags.String("tls-cert", os.Getenv("LEDGER_TLS_CERT"), "PEM file with the Ledger's certificate")
	tlsKey := flags.String("tls-key", os.Getenv("LEDGER_TLS_KEY"), "PEM file with its key")
	allow := flags.String("allow", os.Getenv("LEDGER_ALLOW"), "who may call what: caller=Operation,Operation;caller=*")
	rootKeyFile := flags.String("root-key-file", os.Getenv("LEDGER_ROOT_KEY_FILE"), "file with the hex seed of the root signing key")
	rootDir := flags.String("root-dir", os.Getenv("LEDGER_ROOT_DIR"), "directory the signed roots are written to")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("serve: unexpected argument %q", flags.Arg(0))
	}
	dsn, err := env("LEDGER_APP_DSN")
	if err != nil {
		return err
	}
	shutdown, err := telemetry.Setup(ctx, "ledger", os.Stderr)
	if err != nil {
		return err
	}
	cfg := app.Config{DSN: dsn, Addr: *addr, RootKeyFile: *rootKeyFile, RootDir: *rootDir, MonitorDSN: os.Getenv("LEDGER_MONITOR_DSN")}
	if cfg.Idempotency, err = idempotency.FromEnv("LEDGER"); err != nil {
		return err
	}
	if cfg.TLS, err = mtls.Optional(*tlsCA, *tlsCert, *tlsKey); err != nil {
		return err
	}
	if *allow != "" {
		if cfg.Allow, err = mtls.ParseAllow(*allow); err != nil {
			return err
		}
	}
	a, err := app.New(ctx, cfg)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "serving", "addr", a.Addr())
	err = a.Run(ctx)
	flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, shutdown(flush))
}

// maintain keeps the idempotency keys of the last keepKeys: the window and
// its margin.
func maintain(ctx context.Context, ownerDSN string, c clock.Clock, keepKeys time.Duration) error {
	if err := db.Migrate(ctx, ownerDSN); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	conn, err := pgx.Connect(ctx, ownerDSN)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	now := c.Now()
	if err := db.EnsurePartitions(ctx, conn, now, now.AddDate(0, db.MonthsAhead, 0)); err != nil {
		return err
	}
	dropped, err := db.DropKeyPartitions(ctx, conn, now.Add(-keepKeys))
	if len(dropped) > 0 {
		slog.InfoContext(ctx, "maintain: dropped idempotency keys", "partitions", len(dropped), "last", dropped[len(dropped)-1])
	}
	return err
}
