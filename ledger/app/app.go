// Package app wires the Ledger service up from configuration. It is the one
// package of the Ledger that code outside it may import: its cmd, and the
// simulator.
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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/raphi011/cbs/ledger/internal/api"
	"github.com/raphi011/cbs/ledger/internal/chain"
	"github.com/raphi011/cbs/ledger/internal/holds"
	"github.com/raphi011/cbs/ledger/internal/monitor"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/idempotency"
	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/telemetry"
	"github.com/raphi011/cbs/platform/tenant"
)

type Config struct {
	DSN  string // connection string of ledger_app
	Addr string // listen address; loopback only, unless TLS is set

	// TLS makes the listener accept only callers with a certificate of its
	// CA, and Allow then says which caller may call which operation. The
	// tenant header of such a caller is trusted. Without TLS every caller
	// is trusted, so the address must be loopback.
	TLS   *mtls.Files
	Allow mtls.Allow

	// MonitorDSN is the database the invariant monitor reads, as ledger_app:
	// a replica. Empty: the database of DSN.
	MonitorDSN string

	RootKeyFile string // hex seed of the Ed25519 key that signs roots
	RootDir     string // directory the roots and manifests are written to

	Clock clock.Clock // nil: the system clock

	// Zero values take the defaults below.
	ExpiryInterval  time.Duration // between passes of the hold expiry worker
	RootInterval    time.Duration // between root cuts
	MonitorInterval time.Duration // between passes of the invariant monitor
	MonitorSample   int           // accounts the monitor checks per tenant and pass
	MonitorWindow   time.Duration // how far back the monitor checks transactions

	// How long a command may be replayed, and how much longer its key is
	// kept (ch. 10). Zero: idempotency.Default.
	Idempotency idempotency.Window
}

const (
	DefaultExpiryInterval  = time.Second
	DefaultRootInterval    = time.Hour
	DefaultMonitorInterval = time.Minute
	DefaultMonitorSample   = 100
	DefaultMonitorWindow   = time.Hour
)

// App is the Ledger service, listening but not yet serving.
type App struct {
	cfg      Config
	pool     *pgxpool.Pool
	router   *tenant.Router
	monitors *tenant.Router // what the invariant monitor reads; router, or a replica
	signer   chain.Signer
	sink     chain.RootSink
	listener net.Listener
	server   *http.Server
	passes   metric.Int64Counter
}

// New checks the configuration, connects to the database and opens the
// listener. Run serves; Close gives up an App that never ran.
func New(ctx context.Context, cfg Config) (*App, error) {
	if cfg.DSN == "" || cfg.RootKeyFile == "" || cfg.RootDir == "" {
		return nil, errors.New("ledger: database, root key file and root directory must all be configured")
	}
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("ledger: listen address: %w", err)
	}
	var tlsConfig *tls.Config
	switch ip := net.ParseIP(host); {
	case cfg.TLS != nil && len(cfg.Allow) == 0:
		return nil, errors.New("ledger: TLS without an allow-list refuses every caller")
	case cfg.TLS != nil:
		if tlsConfig, err = cfg.TLS.Server(); err != nil {
			return nil, fmt.Errorf("ledger: %w", err)
		}
	case len(cfg.Allow) > 0:
		return nil, errors.New("ledger: an allow-list needs TLS: without it a caller has no name")
	case host != "localhost" && (ip == nil || !ip.IsLoopback()):
		return nil, fmt.Errorf("ledger: listen address %q is not a loopback address, and TLS is not configured", cfg.Addr)
	}
	signer, err := chain.LoadKeySigner(cfg.RootKeyFile)
	if err != nil {
		return nil, fmt.Errorf("ledger: root key: %w", err)
	}
	cfg.Clock = cmp.Or[clock.Clock](cfg.Clock, clock.System{})
	cfg.ExpiryInterval = cmp.Or(cfg.ExpiryInterval, DefaultExpiryInterval)
	cfg.RootInterval = cmp.Or(cfg.RootInterval, DefaultRootInterval)
	cfg.MonitorInterval = cmp.Or(cfg.MonitorInterval, DefaultMonitorInterval)
	cfg.MonitorSample = cmp.Or(cfg.MonitorSample, DefaultMonitorSample)
	cfg.MonitorWindow = cmp.Or(cfg.MonitorWindow, DefaultMonitorWindow)
	cfg.Idempotency = cmp.Or(cfg.Idempotency, idempotency.Default)
	if err := cfg.Idempotency.Valid(); err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}

	passes, err := otel.Meter("github.com/raphi011/cbs/ledger").Int64Counter("ledger.monitor.passes",
		metric.WithDescription("Passes of the invariant monitor, by result: ok, violation (an invariant is broken) or error (a check could not run)."))
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.New(ctx, cfg.DSN)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ledger: database: %w", err)
	}
	router := &tenant.Router{Default: pool}
	monitors := router
	if cfg.MonitorDSN != "" {
		replica, err := pgxpool.New(ctx, cfg.MonitorDSN)
		if err == nil {
			if err = replica.Ping(ctx); err != nil {
				replica.Close()
			}
		}
		if err != nil {
			pool.Close()
			return nil, fmt.Errorf("ledger: monitor database: %w", err)
		}
		monitors = &tenant.Router{Default: replica}
	}
	a := &App{cfg: cfg, pool: pool, router: router, monitors: monitors, signer: signer, sink: chain.DirSink(cfg.RootDir), passes: passes}
	if a.listener, err = net.Listen("tcp", cfg.Addr); err != nil {
		a.closePools()
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle(api.NewHandler(router, cfg.Clock, cfg.Idempotency, tenant.HeaderResolver{}, connect.WithInterceptors(telemetry.Interceptor())))
	// gRPC needs HTTP/2, and without TLS that is h2c.
	var handler http.Handler = mux
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	if tlsConfig == nil {
		protocols.SetUnencryptedHTTP2(true)
	} else {
		protocols.SetHTTP2(true)
		handler = cfg.Allow.Handler(mux)
	}
	a.server = &http.Server{Handler: handler, TLSConfig: tlsConfig, Protocols: protocols, ReadHeaderTimeout: 10 * time.Second}
	return a, nil
}

func (a *App) closePools() {
	a.pool.Close()
	if a.monitors != a.router {
		a.monitors.Default.Close()
	}
}

// serve serves the listener until the server is shut down.
func (a *App) serve() error {
	if a.server.TLSConfig != nil {
		return a.server.ServeTLS(a.listener, "", "")
	}
	return a.server.Serve(a.listener)
}

// Addr is the address the App listens on.
func (a *App) Addr() string { return a.listener.Addr().String() }

// Close releases the listener and the pool of an App that is not running.
func (a *App) Close() {
	_ = a.listener.Close()
	a.closePools()
}

// Run serves the API and runs the hold expiry worker, the root cuts and the
// invariant monitor until ctx is done. It returns when all of them stopped.
func (a *App) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var jobs sync.WaitGroup
	jobs.Go(func() { holds.RunExpiry(ctx, a.router, a.cfg.Clock, a.cfg.ExpiryInterval) })
	jobs.Go(func() { every(ctx, a.cfg.RootInterval, a.cutRoots) })
	jobs.Go(func() { every(ctx, a.cfg.MonitorInterval, a.monitor) })
	jobs.Go(func() {
		<-ctx.Done()
		// Requests in flight get this long; a command that is cut off was
		// not committed, or is found under its idempotency key.
		grace, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		if err := a.server.Shutdown(grace); err != nil {
			_ = a.server.Close()
		}
	})
	err := a.serve()
	cancel()
	jobs.Wait()
	a.closePools()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// every calls pass now and then once per interval until ctx is done.
func every(ctx context.Context, interval time.Duration, pass func(context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *App) cutRoots(ctx context.Context) {
	if err := chain.CutRoots(ctx, a.router, a.cfg.Clock, a.signer, a.sink); err != nil && ctx.Err() == nil {
		slog.ErrorContext(ctx, "root cut", "error", err)
	}
}

// monitor is one pass of the invariant monitor, counted by its result.
func (a *App) monitor(ctx context.Context) {
	err := a.CheckInvariants(ctx)
	if ctx.Err() != nil {
		return // cut off by the shutdown, not a result
	}
	result := "ok"
	switch {
	case errors.Is(err, monitor.ErrViolation):
		result = "violation"
		slog.ErrorContext(ctx, "invariant violated", "error", err)
	case err != nil:
		result = "error"
		slog.ErrorContext(ctx, "invariant monitor", "error", err)
	}
	a.passes.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}

// CheckInvariants is one pass of the invariant monitor. An error that wraps
// nothing of the database is a broken invariant. End-to-end tests of other
// services end with it.
func (a *App) CheckInvariants(ctx context.Context) error {
	return monitor.Run(ctx, a.monitors, a.cfg.Clock, monitor.Options{Sample: a.cfg.MonitorSample, Window: a.cfg.MonitorWindow})
}

// Check is one pass of the invariant monitor on a database, as ledger_app,
// without a service: `ledger admin check-invariants`.
func Check(ctx context.Context, dsn string, c clock.Clock) error {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	return monitor.Run(ctx, &tenant.Router{Default: pool}, c, monitor.Options{Sample: DefaultMonitorSample, Window: DefaultMonitorWindow})
}

// CreateTenant registers a new active tenant and returns its id. It needs
// the owner role: ledger_app can read the tenant list, not write it.
func CreateTenant(ctx context.Context, ownerDSN string, c clock.Clock) (id.ID, error) {
	conn, err := pgx.Connect(ctx, ownerDSN)
	if err != nil {
		return id.ID{}, err
	}
	defer conn.Close(ctx)
	tenantID := id.New(c)
	return tenantID, store.New(conn).CreateTenant(ctx, tenantID)
}
