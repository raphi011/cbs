// Command console is the back-office console binary.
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

	"github.com/raphi011/cbs/console/app"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/telemetry"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "console:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("console", flag.ContinueOnError)
	addr := flags.String("addr", cmp.Or(os.Getenv("CONSOLE_ADDR"), "127.0.0.1:8082"), "listen address, loopback only")
	coreURL := flags.String("core-url", cmp.Or(os.Getenv("CONSOLE_CORE_URL"), "http://127.0.0.1:8081"), "base URL of Core")
	// A placeholder until staff sign in (chunk 4): the tenant then comes
	// from the user's credential.
	tenant := flags.String("tenant", os.Getenv("CONSOLE_TENANT"), "tenant id the console acts for")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		return cmp.Or(err, fmt.Errorf("unexpected argument %q", flags.Arg(0)))
	}
	tenantID, err := id.Parse(*tenant)
	if err != nil || tenantID.IsZero() {
		return errors.New("-tenant (CONSOLE_TENANT) is not a tenant id")
	}
	shutdown, err := telemetry.Setup(ctx, "console", os.Stderr)
	if err != nil {
		return err
	}
	a, err := app.New(app.Config{Addr: *addr, CoreURL: *coreURL, Tenant: tenantID})
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "serving", "addr", a.Addr())
	err = a.Run(ctx)
	flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, shutdown(flush))
}
