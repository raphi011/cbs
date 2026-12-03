// Command ledger is the Ledger service binary.
package main

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/raphi011/cbs/ledger/app"
	"github.com/raphi011/cbs/ledger/db"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/fieldcrypt"
	"github.com/raphi011/cbs/platform/telemetry"
)

const usage = `usage: ledger <command>

  serve      serve the API and run the hold expiry worker, the root cuts and
             the invariant monitor. Flags, each with an environment variable
             as its default:
               -addr           LEDGER_ADDR           listen address, loopback only (127.0.0.1:8080)
               -root-key-file  LEDGER_ROOT_KEY_FILE  file with the hex seed of the Ed25519 key that signs roots
               -root-dir       LEDGER_ROOT_DIR       directory the signed roots are written to
             Secrets come from the environment only:
               LEDGER_APP_DSN     connection string for ledger_app
               LEDGER_FIELD_KEYS  keys for personal metadata fields, as
                                  id:hex,id:hex with 32-byte keys; the first
                                  encrypts new values
             Telemetry is exported when OTEL_EXPORTER_OTLP_ENDPOINT is set.

  maintain   apply migrations and create the monthly partitions for the
             current month and the next 6. Run at deploy and daily.
             Needs LEDGER_OWNER_DSN, a connection string for ledger_owner.

  admin create-tenant
             register a new tenant and print its id.
             Needs LEDGER_OWNER_DSN.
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
		return maintain(ctx, dsn, clock.System{})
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
	addr := flags.String("addr", cmp.Or(os.Getenv("LEDGER_ADDR"), "127.0.0.1:8080"), "listen address, loopback only")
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
	keys, err := parseFieldKeys(os.Getenv("LEDGER_FIELD_KEYS"))
	if err != nil {
		return err
	}
	shutdown, err := telemetry.Setup(ctx, "ledger", os.Stderr)
	if err != nil {
		return err
	}
	a, err := app.New(ctx, app.Config{DSN: dsn, Addr: *addr, Keys: keys, RootKeyFile: *rootKeyFile, RootDir: *rootDir})
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "serving", "addr", a.Addr())
	err = a.Run(ctx)
	flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, shutdown(flush))
}

// parseFieldKeys reads LEDGER_FIELD_KEYS: id:hex pairs separated by commas,
// the first being the key for new values. The dev form of a KeyProvider.
func parseFieldKeys(s string) (fieldcrypt.Static, error) {
	keys := fieldcrypt.Static{Keys: map[string][]byte{}}
	if s == "" {
		return keys, errors.New("LEDGER_FIELD_KEYS is not set")
	}
	for pair := range strings.SplitSeq(s, ",") {
		keyID, hexKey, ok := strings.Cut(pair, ":")
		key, err := hex.DecodeString(hexKey)
		_, twice := keys.Keys[keyID]
		// The key itself is never part of the message.
		if !ok || keyID == "" || err != nil || len(key) != fieldcrypt.KeySize || twice {
			return keys, fmt.Errorf("LEDGER_FIELD_KEYS: entry %d must be id:hex with a unique id and a %d-byte key", len(keys.Keys)+1, fieldcrypt.KeySize)
		}
		keys.Keys[keyID] = key
		if keys.CurrentID == "" {
			keys.CurrentID = keyID
		}
	}
	return keys, nil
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
