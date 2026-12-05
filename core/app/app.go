// Package app wires Core up from configuration. It is the one package of
// Core that code outside it may import: its cmd, the simulator and the
// end-to-end tests.
package app

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/raphi011/cbs/api/gen/cbs/ports/v1/portsv1connect"
	"github.com/raphi011/cbs/core/internal/api"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/hooks"
	"github.com/raphi011/cbs/core/internal/ledgerclient"
	"github.com/raphi011/cbs/core/internal/scheduler"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/idempotency"
	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/telemetry"
	"github.com/raphi011/cbs/platform/tenant"
)

type Config struct {
	DSN       string // connection string of core_app
	Addr      string // listen address; loopback only until callers authenticate
	LedgerURL string // base URL of the Ledger
	// LedgerTLS is Core's certificate for the Ledger and the CA of the
	// Ledger's. Nil: the Ledger is called without TLS.
	LedgerTLS *mtls.Files

	// ServiceAddr, if set, is a second listener, for the platform's own
	// services such as the Gateway with its rail adapters. It accepts only
	// callers with a certificate of ServiceTLS's CA. ServiceAllow says which
	// caller may call which operation, ServiceTypeCodes the prefixes of the
	// type codes each may book. The tenant header of such a caller is trusted.
	ServiceAddr      string
	ServiceTLS       *mtls.Files
	ServiceAllow     mtls.Allow
	ServiceTypeCodes mtls.Allow

	// Callers are staff with a token of this OpenID Connect issuer, made
	// out to this audience: the console's client id.
	OIDCIssuer   string
	OIDCAudience string

	// LedgerHTTP sends the calls to the Ledger; nil is a client with a
	// timeout, and with LedgerTLS. The simulator and the tests put faults
	// here.
	LedgerHTTP connect.HTTPClient
	Clock      clock.Clock // nil: the system clock

	// HookURL is the base URL of the hook host, which answers the
	// pre-commit hooks (cbs.ports.v1.HookService); HookTLS is Core's
	// certificate for it and the CA of its own. Without a URL every hook
	// fails by its policy. HookHTTP sends the calls instead, if set; the
	// tests put a hook that stalls here.
	HookURL  string
	HookTLS  *mtls.Files
	HookHTTP connect.HTTPClient

	// The scheduler. Zero values take the defaults below.
	RecoveryInterval time.Duration // between passes of the intent recovery
	RecoveryAge      time.Duration // how long an intent is pending before recovery takes it
	RecoveryAttempts int           // failed passes after which an intent is stuck
	DispatchInterval time.Duration // between looks for days to close and closures to complete
	JobAttempts      int           // tries of a day close or a closure before it is a failed job

	// How long a command may be replayed, and how much longer its key is
	// kept (ch. 10). Zero: idempotency.Default.
	Idempotency idempotency.Window
}

const (
	DefaultRecoveryInterval = 30 * time.Second
	DefaultRecoveryAge      = time.Minute
	DefaultRecoveryAttempts = 10 // with the interval: stuck after five minutes
	DefaultDispatchInterval = time.Minute
	DefaultJobAttempts      = 5 // River waits attempt^4 seconds between them: about six minutes
)

// App is Core, listening but not yet serving.
type App struct {
	cfg      Config
	pool     *pgxpool.Pool
	service  *api.Service
	listener net.Listener
	server   *http.Server
	// For the platform's services; nil without Config.ServiceAddr.
	serviceListener net.Listener
	serviceServer   *http.Server
}

// New checks the configuration, connects to the database and opens the
// listener. Run serves; Close gives up an App that never ran.
func New(ctx context.Context, cfg Config) (*App, error) {
	if cfg.DSN == "" || cfg.LedgerURL == "" || cfg.OIDCIssuer == "" || cfg.OIDCAudience == "" {
		return nil, errors.New("core: database, Ledger URL, OIDC issuer and audience must all be configured")
	}
	// The listener has no TLS, and a token that is read off the wire can be
	// used until it expires, so it must not be reachable from another host.
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("core: listen address: %w", err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("core: listen address %q is not a loopback address", cfg.Addr)
	}
	var serviceTLS *tls.Config
	switch {
	case cfg.ServiceAddr == "" && (cfg.ServiceTLS != nil || len(cfg.ServiceAllow) > 0 || len(cfg.ServiceTypeCodes) > 0):
		return nil, errors.New("core: service TLS, allow-list and type codes need a service listen address")
	case cfg.ServiceAddr == "":
	case cfg.ServiceTLS == nil || len(cfg.ServiceAllow) == 0:
		return nil, errors.New("core: the service listener needs TLS, and an allow-list: without one it refuses every caller")
	default:
		if serviceTLS, err = cfg.ServiceTLS.Server(); err != nil {
			return nil, fmt.Errorf("core: %w", err)
		}
	}
	cfg.Clock = cmp.Or[clock.Clock](cfg.Clock, clock.System{})
	if cfg.LedgerHTTP, err = ledgerHTTP(cfg.LedgerHTTP, cfg.LedgerTLS); err != nil {
		return nil, err
	}
	var hookHost portsv1connect.HookServiceClient
	switch {
	case cfg.HookURL == "" && (cfg.HookTLS != nil || cfg.HookHTTP != nil):
		return nil, errors.New("core: the hook host's TLS and client need its URL")
	case cfg.HookURL != "":
		// No timeout of its own: each call has its policy's.
		client := cmp.Or[connect.HTTPClient](cfg.HookHTTP, http.DefaultClient)
		if cfg.HookHTTP == nil && cfg.HookTLS != nil {
			tlsConfig, err := cfg.HookTLS.Client()
			if err != nil {
				return nil, fmt.Errorf("core: %w", err)
			}
			client = &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true}}
		}
		hookHost = hooks.NewClient(client, cfg.HookURL)
	}
	cfg.RecoveryInterval = cmp.Or(cfg.RecoveryInterval, DefaultRecoveryInterval)
	cfg.RecoveryAge = cmp.Or(cfg.RecoveryAge, DefaultRecoveryAge)
	cfg.RecoveryAttempts = cmp.Or(cfg.RecoveryAttempts, DefaultRecoveryAttempts)
	cfg.DispatchInterval = cmp.Or(cfg.DispatchInterval, DefaultDispatchInterval)
	cfg.JobAttempts = cmp.Or(cfg.JobAttempts, DefaultJobAttempts)
	cfg.Idempotency = cmp.Or(cfg.Idempotency, idempotency.Default)
	if err := cfg.Idempotency.Valid(); err != nil {
		return nil, fmt.Errorf("core: %w", err)
	}

	pool, err := pgxpool.New(ctx, cfg.DSN)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("core: database: %w", err)
	}
	staff, err := authz.New(ctx, cfg.OIDCIssuer, cfg.OIDCAudience, pool)
	if err != nil {
		pool.Close()
		return nil, err
	}
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		pool.Close()
		return nil, err
	}
	queue, err := scheduler.NewQueue(pool)
	if err != nil {
		_ = listener.Close()
		pool.Close()
		return nil, err
	}
	service := api.New(&tenant.Router{Default: pool}, cfg.Clock, ledgerclient.New(cfg.LedgerHTTP, cfg.LedgerURL), hookHost, queue,
		api.Limits{RecoveryAge: cfg.RecoveryAge, RecoveryAttempts: cfg.RecoveryAttempts, Keys: cfg.Idempotency})
	mux := http.NewServeMux()
	mux.Handle(service.Handler(staff.Authenticate, connect.WithInterceptors(telemetry.Interceptor())))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true) // gRPC without TLS
	a := &App{
		cfg: cfg, pool: pool, service: service, listener: listener,
		server: &http.Server{Handler: mux, Protocols: protocols, ReadHeaderTimeout: 10 * time.Second},
	}
	if serviceTLS != nil {
		if a.serviceListener, err = net.Listen("tcp", cfg.ServiceAddr); err != nil {
			a.Close()
			return nil, err
		}
		services := http.NewServeMux()
		services.Handle(service.ServiceHandler(cfg.ServiceTypeCodes, connect.WithInterceptors(telemetry.Interceptor())))
		a.serviceServer = &http.Server{Handler: cfg.ServiceAllow.Handler(services), TLSConfig: serviceTLS, ReadHeaderTimeout: 10 * time.Second}
	}
	return a, nil
}

// ledgerHTTP is the client for the calls to the Ledger: the one given, or
// one with a timeout that presents Core's certificate if there is one.
func ledgerHTTP(given connect.HTTPClient, files *mtls.Files) (connect.HTTPClient, error) {
	if given != nil {
		return given, nil
	}
	client := &http.Client{Timeout: 30 * time.Second}
	if files != nil {
		cfg, err := files.Client()
		if err != nil {
			return nil, fmt.Errorf("core: %w", err)
		}
		client.Transport = &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true}
	}
	return client, nil
}

// Addr is the address the App listens on.
func (a *App) Addr() string { return a.listener.Addr().String() }

// ServiceAddr is the address the App listens on for the platform's
// services, or "" if it has no such listener.
func (a *App) ServiceAddr() string {
	if a.serviceListener == nil {
		return ""
	}
	return a.serviceListener.Addr().String()
}

// Close releases the listeners and the pool of an App that is not running.
func (a *App) Close() {
	_ = a.listener.Close()
	if a.serviceListener != nil {
		_ = a.serviceListener.Close()
	}
	a.pool.Close()
}

// Recover is one pass of the intent recovery over intents pending for at
// least minAge. Run does it on a schedule.
func (a *App) Recover(ctx context.Context, minAge time.Duration) (completed int, err error) {
	return a.service.Recover(ctx, minAge)
}

// SuspenseControl compares what a tenant's suspense items say its suspense
// accounts hold with their balances at the Ledger, and returns the
// differences as text.
func (a *App) SuspenseControl(ctx context.Context, tenantID id.ID) ([]string, error) {
	return a.service.SuspenseControl(ctx, tenantID)
}

// Dispatch does once, and at once, what the scheduler's jobs do when they
// are due: it closes the business dates that have reached their cut-off,
// does the next step of every fee that is owed and completes the closures
// that can be completed, and counts each. Before those it opens the
// internal accounts that entities lack. It stops at the first failure. Run does it on a schedule; the simulator and the tests call it,
// because the schedule follows the wall clock and not Config.Clock.
func (a *App) Dispatch(ctx context.Context) (closed, fees, closures int, err error) {
	closes, charges, completions, openings, err := a.service.Due(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, job := range openings {
		if err := a.service.InternalAccounts(ctx, job); err != nil {
			return 0, 0, 0, err
		}
	}
	for _, job := range closes {
		if err := a.service.CloseDay(ctx, job); err != nil {
			return closed, 0, 0, err
		}
		closed++
	}
	for _, job := range charges {
		if err := a.service.Fee(ctx, job, "dispatch:"+id.New(a.cfg.Clock).String()); err != nil {
			return closed, fees, 0, err
		}
		fees++
	}
	for _, job := range completions {
		if err := a.service.Closure(ctx, job, "dispatch:"+id.New(a.cfg.Clock).String()); err != nil {
			return closed, fees, closures, err
		}
		closures++
	}
	return closed, fees, closures, nil
}

// Run serves the API and runs the scheduler until ctx is done.
func (a *App) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopJobs, err := scheduler.Start(ctx, a.pool, a.service, scheduler.Config{
		RecoveryInterval: a.cfg.RecoveryInterval, DispatchInterval: a.cfg.DispatchInterval, JobAttempts: a.cfg.JobAttempts,
	})
	if err != nil {
		a.Close()
		return fmt.Errorf("core: scheduler: %w", err)
	}
	var jobs sync.WaitGroup
	jobs.Go(func() {
		<-ctx.Done()
		// Requests in flight get this long; a command that is cut off left
		// an intent, which the next start recovers.
		grace, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		if err := a.server.Shutdown(grace); err != nil {
			_ = a.server.Close()
		}
		if a.serviceServer != nil {
			if err := a.serviceServer.Shutdown(grace); err != nil {
				_ = a.serviceServer.Close()
			}
		}
		// A job that is cut off is run again: each can be repeated.
		if err := stopJobs(grace); err != nil {
			slog.ErrorContext(ctx, "core: scheduler did not stop", "error", err)
		}
	})
	if a.serviceServer != nil {
		jobs.Go(func() {
			// Without it the rails are cut off: Core ends as a whole.
			if err := a.serviceServer.ServeTLS(a.serviceListener, "", ""); !errors.Is(err, http.ErrServerClosed) {
				slog.ErrorContext(ctx, "core: service listener failed", "error", err)
				cancel()
			}
		})
	}
	err = a.server.Serve(a.listener)
	cancel()
	jobs.Wait()
	a.pool.Close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
