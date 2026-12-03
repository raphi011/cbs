// Package app wires Core up from configuration. It is the one package of
// Core that code outside it may import: its cmd, the simulator and the
// end-to-end tests.
package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/raphi011/cbs/core/internal/api"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/ledgerclient"
	"github.com/raphi011/cbs/platform/clock"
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

	// Callers are staff with a token of this OpenID Connect issuer, made
	// out to this audience: the console's client id.
	OIDCIssuer   string
	OIDCAudience string

	// LedgerHTTP sends the calls to the Ledger; nil is a client with a
	// timeout, and with LedgerTLS. The simulator and the tests put faults
	// here.
	LedgerHTTP connect.HTTPClient
	Clock      clock.Clock // nil: the system clock

	// Zero values take the defaults below.
	RecoveryInterval time.Duration // between passes of the intent recovery
	RecoveryAge      time.Duration // how long an intent is pending before recovery takes it
}

const (
	DefaultRecoveryInterval = 30 * time.Second
	DefaultRecoveryAge      = time.Minute
)

// App is Core, listening but not yet serving.
type App struct {
	cfg      Config
	pool     *pgxpool.Pool
	service  *api.Service
	listener net.Listener
	server   *http.Server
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
	cfg.Clock = cmp.Or[clock.Clock](cfg.Clock, clock.System{})
	if cfg.LedgerHTTP, err = ledgerHTTP(cfg.LedgerHTTP, cfg.LedgerTLS); err != nil {
		return nil, err
	}
	cfg.RecoveryInterval = cmp.Or(cfg.RecoveryInterval, DefaultRecoveryInterval)
	cfg.RecoveryAge = cmp.Or(cfg.RecoveryAge, DefaultRecoveryAge)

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
	service := api.New(&tenant.Router{Default: pool}, cfg.Clock, ledgerclient.New(cfg.LedgerHTTP, cfg.LedgerURL))
	mux := http.NewServeMux()
	mux.Handle(service.Handler(staff.Authenticate, connect.WithInterceptors(telemetry.Interceptor())))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true) // gRPC without TLS
	return &App{
		cfg: cfg, pool: pool, service: service, listener: listener,
		server: &http.Server{Handler: mux, Protocols: protocols, ReadHeaderTimeout: 10 * time.Second},
	}, nil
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

// Close releases the listener and the pool of an App that is not running.
func (a *App) Close() {
	_ = a.listener.Close()
	a.pool.Close()
}

// Recover is one pass of the intent recovery over intents pending for at
// least minAge. Run does it on a schedule.
func (a *App) Recover(ctx context.Context, minAge time.Duration) (completed int, err error) {
	return a.service.Recover(ctx, minAge)
}

// Run serves the API and recovers pending intents until ctx is done.
func (a *App) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var jobs sync.WaitGroup
	jobs.Go(func() {
		// shortcut: a ticker in every Core process, River takes the job over in chunk 6.
		ticker := time.NewTicker(a.cfg.RecoveryInterval)
		defer ticker.Stop()
		for {
			if n, err := a.Recover(ctx, a.cfg.RecoveryAge); err != nil && ctx.Err() == nil {
				slog.ErrorContext(ctx, "intent recovery", "completed", n, "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	jobs.Go(func() {
		<-ctx.Done()
		// Requests in flight get this long; a command that is cut off left
		// an intent, which the next start recovers.
		grace, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		if err := a.server.Shutdown(grace); err != nil {
			_ = a.server.Close()
		}
	})
	err := a.server.Serve(a.listener)
	cancel()
	jobs.Wait()
	a.pool.Close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
