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
	"github.com/raphi011/cbs/platform/idempotency"
	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/telemetry"
)

const usage = `usage: core <command>

  serve      serve the API and run the scheduler: intent recovery, day
             close, closures. Flags, each with an
             environment variable as its default:
               -addr        CORE_ADDR        listen address, loopback only (127.0.0.1:8081)
               -ledger-url  CORE_LEDGER_URL  base URL of the Ledger (http://127.0.0.1:8080)
             Callers are staff with a token of an OpenID Connect issuer:
               -oidc-issuer    CORE_OIDC_ISSUER    the issuer's URL
               -oidc-audience  CORE_OIDC_AUDIENCE  the audience of the tokens, the console's client id
             For a Ledger that takes only callers with a certificate (an
             https URL), all three; bootstrap-tenant takes them too:
               -ledger-tls-ca    CORE_LEDGER_TLS_CA    PEM file with the CA of the Ledger's certificate
               -ledger-tls-cert  CORE_LEDGER_TLS_CERT  PEM file with Core's certificate
               -ledger-tls-key   CORE_LEDGER_TLS_KEY   PEM file with its key
             A second listener for the platform's services, such as the
             Gateway's rail adapters: callers with a certificate only, their
             tenant in the request's header. All five, or none:
               -service-addr        CORE_SERVICE_ADDR        listen address
               -service-tls-ca      CORE_SERVICE_TLS_CA      PEM file with the CA of the callers' certificates
               -service-tls-cert    CORE_SERVICE_TLS_CERT    PEM file with Core's certificate
               -service-tls-key     CORE_SERVICE_TLS_KEY     PEM file with its key
               -service-allow       CORE_SERVICE_ALLOW       caller=Operation,Operation;caller=...
               -service-type-codes  CORE_SERVICE_TYPE_CODES  caller=PREFIX,PREFIX;... of the type codes a caller may book
             The host of the pre-commit hooks, which a command of a
             transaction type with a hook policy asks before the Ledger.
             Without it such a command fails by its policy. The three
             files for a host that takes only callers with a certificate:
               -hook-url       CORE_HOOK_URL       base URL of the hook host
               -hook-tls-ca    CORE_HOOK_TLS_CA    PEM file with the CA of the host's certificate
               -hook-tls-cert  CORE_HOOK_TLS_CERT  PEM file with Core's certificate
               -hook-tls-key   CORE_HOOK_TLS_KEY   PEM file with its key
             Secrets come from the environment only:
               CORE_APP_DSN  connection string for core_app
             Telemetry is exported when OTEL_EXPORTER_OTLP_ENDPOINT is set.

  maintain   apply migrations, create the partitions of the outbox and of
             the idempotency keys for the next 90 days, drop the outbox's
             older than 7 days once the relay has published them, and the
             keys past the idempotency window and its margin. Run at deploy,
             and daily.
             Needs CORE_OWNER_DSN, a connection string for core_owner.

  serve and maintain take the same two durations from the environment:
    CORE_IDEMPOTENCY_WINDOW  how long ago a command may have been issued (24h)
    CORE_IDEMPOTENCY_MARGIN  how much longer its key is kept (24h)

  admin bootstrap-tenant <tenant id>
             give a tenant of the Ledger its reference data: calendar, asset
             EUR, entity, cash clearing account, the current account product
             and the posting rules of deposits and withdrawals.
             Needs CORE_OWNER_DSN and CORE_APP_DSN; takes -ledger-url, and
             when the calendar's business dates end:
               -cut-off  time of day, HH:MM up to 24:00 (24:00)
               -zone     IANA time zone of the cut-off (UTC)
             and the current account's monthly fee:
               -monthly-fee             in the asset's smallest unit (0)
               -fee-insufficient-funds  overdraw, partial, defer or waive (overdraw)

  admin set-staff-role <tenant id> <subject> <maker|checker> [entity code...]
             give the subject of the issuer's tokens a tenant, a role in it
             and the legal entities they work for, replacing what it had.
             Without entity codes: every entity, also one created later,
             which a command about the whole tenant needs.
             Needs CORE_OWNER_DSN.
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
	tlsCA := flags.String("ledger-tls-ca", os.Getenv("CORE_LEDGER_TLS_CA"), "PEM file with the CA of the Ledger's certificate")
	tlsCert := flags.String("ledger-tls-cert", os.Getenv("CORE_LEDGER_TLS_CERT"), "PEM file with Core's certificate")
	tlsKey := flags.String("ledger-tls-key", os.Getenv("CORE_LEDGER_TLS_KEY"), "PEM file with its key")
	serviceAddr := flags.String("service-addr", os.Getenv("CORE_SERVICE_ADDR"), "serve: listen address for the platform's services")
	serviceCA := flags.String("service-tls-ca", os.Getenv("CORE_SERVICE_TLS_CA"), "serve: PEM file with the CA of the services' certificates")
	serviceCert := flags.String("service-tls-cert", os.Getenv("CORE_SERVICE_TLS_CERT"), "serve: PEM file with Core's certificate for them")
	serviceKey := flags.String("service-tls-key", os.Getenv("CORE_SERVICE_TLS_KEY"), "serve: PEM file with its key")
	serviceAllow := flags.String("service-allow", os.Getenv("CORE_SERVICE_ALLOW"), "serve: caller=Operation,Operation;caller=...")
	serviceTypeCodes := flags.String("service-type-codes", os.Getenv("CORE_SERVICE_TYPE_CODES"), "serve: caller=PREFIX,PREFIX;... of the type codes a caller may book")
	hookURL := flags.String("hook-url", os.Getenv("CORE_HOOK_URL"), "serve: base URL of the hook host")
	hookCA := flags.String("hook-tls-ca", os.Getenv("CORE_HOOK_TLS_CA"), "serve: PEM file with the CA of the hook host's certificate")
	hookCert := flags.String("hook-tls-cert", os.Getenv("CORE_HOOK_TLS_CERT"), "serve: PEM file with Core's certificate for it")
	hookKey := flags.String("hook-tls-key", os.Getenv("CORE_HOOK_TLS_KEY"), "serve: PEM file with its key")
	issuer := flags.String("oidc-issuer", os.Getenv("CORE_OIDC_ISSUER"), "URL of the OpenID Connect issuer of staff tokens")
	audience := flags.String("oidc-audience", os.Getenv("CORE_OIDC_AUDIENCE"), "audience of the tokens: the console's client id")
	recoveryInterval := flags.Duration("recovery-interval", 0, "serve: between passes of the intent recovery (default 30s)")
	recoveryAge := flags.Duration("recovery-age", 0, "serve: how long an intent is pending before recovery takes it (default 1m)")
	recoveryAttempts := flags.Int("recovery-attempts", 0, "serve: failed passes after which an intent is stuck (default 10)")
	cutOff := flags.String("cut-off", "", "bootstrap-tenant: when a business date ends, HH:MM up to 24:00")
	zone := flags.String("zone", "", "bootstrap-tenant: IANA time zone of the cut-off")
	monthlyFee := flags.String("monthly-fee", "", "bootstrap-tenant: the current account's monthly fee, in the asset's smallest unit")
	feeOption := flags.String("fee-insufficient-funds", "", "bootstrap-tenant: overdraw, partial, defer or waive")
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
		files, err := mtls.Optional(*tlsCA, *tlsCert, *tlsKey)
		if err != nil {
			return err
		}
		cfg := app.Config{DSN: dsn, Addr: *addr, LedgerURL: *ledgerURL, LedgerTLS: files, OIDCIssuer: *issuer, OIDCAudience: *audience,
			RecoveryInterval: *recoveryInterval, RecoveryAge: *recoveryAge, RecoveryAttempts: *recoveryAttempts, ServiceAddr: *serviceAddr,
		}
		if cfg.Idempotency, err = idempotency.FromEnv("CORE"); err != nil {
			return err
		}
		if cfg.ServiceTLS, err = mtls.Optional(*serviceCA, *serviceCert, *serviceKey); err != nil {
			return err
		}
		cfg.HookURL = *hookURL
		if cfg.HookTLS, err = mtls.Optional(*hookCA, *hookCert, *hookKey); err != nil {
			return err
		}
		if *serviceAllow != "" {
			if cfg.ServiceAllow, err = mtls.ParseAllow(*serviceAllow); err != nil {
				return err
			}
		}
		if *serviceTypeCodes != "" {
			if cfg.ServiceTypeCodes, err = mtls.ParseAllow(*serviceTypeCodes); err != nil {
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
	case len(args) == 1 && args[0] == "maintain":
		dsn, err := env("CORE_OWNER_DSN")
		if err != nil {
			return err
		}
		if err := db.Migrate(ctx, dsn); err != nil {
			return err
		}
		keys, err := idempotency.FromEnv("CORE")
		if err != nil {
			return err
		}
		now := time.Now()
		if err := db.EnsurePartitions(ctx, dsn, now, now.AddDate(0, 0, db.DaysAhead)); err != nil {
			return err
		}
		if _, err := db.DropKeyPartitions(ctx, dsn, keys.Since(now)); err != nil {
			return err
		}
		// A relay that is behind keeps the old days and fails nothing here:
		// its lag is the signal.
		dropped, err := db.DropPartitions(ctx, dsn, now.AddDate(0, 0, -db.DaysKept), 30*time.Second)
		if errors.Is(err, db.ErrNotPublished) {
			slog.WarnContext(ctx, "outbox: old partitions kept", "reason", err)
			return nil
		}
		if len(dropped) > 0 {
			slog.InfoContext(ctx, "outbox: old partitions dropped", "count", len(dropped), "newest", dropped[len(dropped)-1])
		}
		return err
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
		files, err := mtls.Optional(*tlsCA, *tlsCert, *tlsKey)
		if err != nil {
			return err
		}
		return app.BootstrapTenant(ctx, app.Bootstrap{OwnerDSN: ownerDSN, AppDSN: appDSN, LedgerURL: *ledgerURL, LedgerTLS: files, TenantID: tenantID, CutOff: *cutOff, Zone: *zone, MonthlyFee: *monthlyFee, FeeInsufficientFunds: *feeOption})
	case len(args) >= 5 && args[0] == "admin" && args[1] == "set-staff-role":
		tenantID, err := id.Parse(args[2])
		if err != nil || tenantID.IsZero() {
			return errors.New("set-staff-role: not a tenant id")
		}
		ownerDSN, err := env("CORE_OWNER_DSN")
		if err != nil {
			return err
		}
		return app.SetStaffRole(ctx, ownerDSN, args[3], tenantID, args[4], args[5:]...)
	}
	fmt.Fprint(os.Stderr, usage)
	return errors.New("unknown command")
}
