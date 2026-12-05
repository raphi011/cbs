// Command gateway is the Gateway service binary.
package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	"github.com/raphi011/cbs/gateway/db"
	"github.com/raphi011/cbs/gateway/internal/adapters/simrail"
	"github.com/raphi011/cbs/gateway/internal/coreclient"
	"github.com/raphi011/cbs/gateway/internal/edge"
	"github.com/raphi011/cbs/gateway/internal/fraud"
	"github.com/raphi011/cbs/gateway/internal/hookhost"
	"github.com/raphi011/cbs/gateway/internal/relay"
	"github.com/raphi011/cbs/gateway/internal/synthetic"
	"github.com/raphi011/cbs/gateway/internal/webhooks"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/signing"
	"github.com/raphi011/cbs/platform/telemetry"
)

const usage = `usage: gateway <command>

  relay      publish the events of the Ledger and of Core to the broker, from
             the write-ahead log of their databases. It creates its
             replication slots on the first start; what was committed before
             is not published. One relay runs per pair of databases. It
             waits for a broker that is away; on any other failure it exits,
             and continues from the slots when it is started again. Flags,
             each with an environment variable as its default:
               -brokers     GATEWAY_BROKERS     Kafka seed brokers, comma-separated (localhost:19092)
               -partitions  GATEWAY_PARTITIONS  partitions of a tenant's topics when the relay
                                                creates them (12); never change it for a topic
               -replicas    GATEWAY_REPLICAS    their replication factor (0: the broker's default)
               -status-interval  GATEWAY_STATUS_INTERVAL  how often the position is confirmed to
                                                Postgres (1s); a relay that is killed publishes
                                                at most this much a second time
             Secrets come from the environment only:
               GATEWAY_LEDGER_RELAY_DSN  connection string for ledger_relay
               GATEWAY_CORE_RELAY_DSN    connection string for core_relay
               GATEWAY_RELAY_DSN         connection string for gateway_relay
             Telemetry is exported when OTEL_EXPORTER_OTLP_ENDPOINT is set.
             gateway.relay.lag, in seconds per source, is the alert signal:
             alert above a threshold, and when there is no value.

  webhooks   send each tenant's events from its topics to the endpoints it
             registered, as signed JSON; the endpoints and what they are
             owed are in the Gateway's database. An event that fails every
             attempt is parked and holds back the later events of its
             account for that endpoint, until "admin replay". Flags, each
             with an environment variable as its default:
               -brokers           GATEWAY_BROKERS           Kafka seed brokers, comma-separated (localhost:19092)
               -wrapping-key-file GATEWAY_WRAPPING_KEY_FILE file with the 32-byte key, in hex, that wraps
                                                            the endpoints' signing keys; the edge and
                                                            "admin add-endpoint" need the same
               -workers           GATEWAY_WORKERS           attempts at a time (20)
               -group             GATEWAY_WEBHOOKS_GROUP    consumer group, one per Gateway database (cbs-webhooks)
               -metadata-interval                           how often the broker is asked for new tenants'
                                                            topics (10s)
               -allow-private-endpoints                     send to http and to private addresses
                                                            as well: dev only
               -schedule                                    the waits after each failed attempt,
                                                            comma-separated, such as 5s,10s: the
                                                            last failure parks (about a day of waits)
             Secrets come from the environment only:
               GATEWAY_APP_DSN  connection string for gateway_app
             gateway.webhooks.attempts counts attempts by outcome; alert on
             outcome "parked".

  edge       serve the public API (cbs.gateway.v1): a tenant's own systems
             add, list and disable their endpoints, list their parked
             streams and replay them. The caller sends a bearer token of
             the identity provider from the client-credentials grant; its
             tenant and scopes are what "admin add-credential" gave its
             subject. Flags, each with an environment variable as its
             default:
               -addr         GATEWAY_EDGE_ADDR    listen address, loopback only (127.0.0.1:8083)
               -oidc-issuer  GATEWAY_OIDC_ISSUER  the identity provider
               -allow-private-endpoints           take endpoints that are http or at a private
                                                  address as well: dev only
             Secrets come from the environment only:
               GATEWAY_APP_DSN  connection string for gateway_app

  simrail    the simulated rail, for dev and tests: serve a scheme that
             exists in this process only (cbs.gateway.v1.SimRailService,
             the tenant in the Cbs-Tenant header, no credential) and turn
             its messages into commands at Core's listener for services:
             payments in to an account or to suspense, payments out as
             hold and capture, returns, settlement. Flags, each with an
             environment variable as its default:
               -addr          GATEWAY_SIMRAIL_ADDR    listen address, loopback only (127.0.0.1:8084)
               -brokers       GATEWAY_BROKERS         Kafka seed brokers, comma-separated (localhost:19092)
               -core-url      GATEWAY_CORE_URL        Core's listener for services
               -core-tls-ca   GATEWAY_CORE_TLS_CA     PEM file with the CA of Core's certificate
               -core-tls-cert GATEWAY_CORE_TLS_CERT   PEM file with the Gateway's certificate
               -core-tls-key  GATEWAY_CORE_TLS_KEY    PEM file with its key
               -asset         GATEWAY_SIMRAIL_ASSET   the code of the rail's asset (EUR)
               -entity        GATEWAY_SIMRAIL_ENTITY  the code of the entity it settles for (MAIN)
               -group         GATEWAY_SIMRAIL_GROUP   consumer group, one per Gateway database (cbs-simrail)
               -metadata-interval                     how often the broker is asked for new tenants'
                                                      topics (10s)
               -step-retry                            how long a message waits for the one it
                                                      follows before it looks again (2s)
             Secrets come from the environment only:
               GATEWAY_APP_DSN  connection string for gateway_app
             It needs the relay: Core's events tell it of cleared suspense
             items and of identifiers that changed.

  hooks      serve the pre-commit hooks (cbs.ports.v1.HookService) to Core,
             which asks about a command before the Ledger: callers with a
             certificate only, their tenant in the request's header. The
             one hook is the simulated screening, for dev and tests: it
             vetoes a payment whose counterparty has a denied name. Flags,
             each with an environment variable as its default:
               -addr      GATEWAY_HOOKS_ADDR      listen address (127.0.0.1:8088)
               -tls-ca    GATEWAY_HOOKS_TLS_CA    PEM file with the CA of the callers' certificates
               -tls-cert  GATEWAY_HOOKS_TLS_CERT  PEM file with the Gateway's certificate
               -tls-key   GATEWAY_HOOKS_TLS_KEY   PEM file with its key
               -allow     GATEWAY_HOOKS_ALLOW     caller=Operation;... (core=PreCommit)
               -deny      GATEWAY_SIMSCREEN_DENY  the denied names, comma-separated

  synthetic  the synthetic-tenant check: every interval, deposit to an
             account of a test tenant and withdraw it again at Core's
             listener for services, and wait for the event of each on a
             webhook. Staff set the tenant up once: an active account for
             the check alone, and an endpoint at the check's address. Its
             certificate needs PostTransaction and the type codes DEPOSIT
             and WITHDRAWAL at Core. Flags, each with an environment
             variable as its default:
               -addr         GATEWAY_SYNTHETIC_ADDR         listen address of the endpoint (127.0.0.1:8087)
               -tenant       GATEWAY_SYNTHETIC_TENANT       the test tenant's id
               -account      GATEWAY_SYNTHETIC_ACCOUNT      the account's id
               -webhook-key  GATEWAY_SYNTHETIC_WEBHOOK_KEY  the public key that signs deliveries, in base64,
                                                            as "admin public-key" prints it
               -amount       GATEWAY_SYNTHETIC_AMOUNT       of each posting, in the asset's smallest unit (1)
               -interval                                    from one round to the next (1m)
               -timeout                                     how long an event may take to arrive (30s)
               -rounds                                      end after that many rounds, with an error
                                                            if one failed (0: never)
               -core-url, -core-tls-ca, -core-tls-cert, -core-tls-key: as simrail
             gateway.synthetic.rounds counts rounds by outcome; alert on
             outcome "failed", and when there is no "ok" for a few intervals.

  maintain   apply the migrations of the Gateway's database, create the
             outbox's partitions for the next 90 days and drop those older
             than 7 days once the relay has published them, as
             GATEWAY_OWNER_DSN. Run at deploy, and daily.

  admin      staff commands on a tenant's endpoints, as GATEWAY_APP_DSN:
               add-endpoint [-restricted] [-allow-private-endpoints] <tenant id> <url>
                    makes the endpoint and its signing key, and prints the
                    endpoint's id, the key's id and its public half in
                    base64: what the receiver verifies with. It gets the
                    events read from now on; a restricted one gets the
                    personal fields too. Needs GATEWAY_WRAPPING_KEY_FILE.
               list-endpoints <tenant id>
               disable-endpoint <tenant id> <endpoint id>
                    for good; what it was still owed is dropped
               parked <tenant id>
                    the streams that wait for a replay, with the last error
               replay <tenant id> <endpoint id> <stream key>
                    send a parked stream again from the event that failed
             and on the credentials of the edge, as GATEWAY_OWNER_DSN:
               add-credential <tenant id> <subject> <scope,scope>
                    the subject is the "sub" of the client's token; the
                    scopes are webhooks:read, webhooks:write and
                    webhooks:restricted. A subject has one credential for
                    good.
               list-credentials <tenant id>
               revoke-credential <subject>
                    for good, from the next request on
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "gateway:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("no command")
	}
	switch args[0] {
	case "relay":
		return runRelay(ctx, args[1:])
	case "webhooks":
		return runWebhooks(ctx, args[1:])
	case "edge":
		return runEdge(ctx, args[1:])
	case "simrail":
		return runSimrail(ctx, args[1:])
	case "hooks":
		return runHooks(ctx, args[1:])
	case "synthetic":
		return runSynthetic(ctx, args[1:])
	case "maintain":
		dsn, err := env("GATEWAY_OWNER_DSN")
		if err != nil {
			return err
		}
		if err := db.Migrate(ctx, dsn); err != nil {
			return err
		}
		now := time.Now()
		if err := db.EnsurePartitions(ctx, dsn, now, now.AddDate(0, 0, db.DaysAhead)); err != nil {
			return err
		}
		// A relay that is behind keeps the old days and fails nothing here:
		// its lag is the signal.
		if _, err := db.DropPartitions(ctx, dsn, now.AddDate(0, 0, -db.DaysKept), 30*time.Second); err != nil && !errors.Is(err, db.ErrNotPublished) {
			return err
		}
		return nil
	case "admin":
		return runAdmin(ctx, args[1:])
	}
	fmt.Fprint(os.Stderr, usage)
	return fmt.Errorf("unknown command %q", args[0])
}

func env(name string) (string, error) {
	if v := os.Getenv(name); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("%s is not set", name)
}

func runWebhooks(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("gateway webhooks", flag.ContinueOnError)
	brokers := flags.String("brokers", cmp.Or(os.Getenv("GATEWAY_BROKERS"), "localhost:19092"), "Kafka seed brokers, comma-separated")
	keyFile := flags.String("wrapping-key-file", os.Getenv("GATEWAY_WRAPPING_KEY_FILE"), "file with the hex key that wraps the endpoints' signing keys")
	workers := flags.Int("workers", envInt("GATEWAY_WORKERS", webhooks.DefaultWorkers), "attempts at a time")
	group := flags.String("group", cmp.Or(os.Getenv("GATEWAY_WEBHOOKS_GROUP"), webhooks.DefaultGroup), "consumer group, one per Gateway database")
	metadataInterval := flags.Duration("metadata-interval", webhooks.DefaultMetadataInterval, "how often the broker is asked for new topics")
	allowPrivate := flags.Bool("allow-private-endpoints", false, "send to http and to private addresses as well: dev only")
	scheduleFlag := flags.String("schedule", "", "the waits after each failed attempt, comma-separated; the last failure parks (about a day of waits)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("webhooks: unexpected argument %q", flags.Arg(0))
	}
	var schedule []time.Duration // nil: the default
	if *scheduleFlag != "" {
		var err error
		if schedule, err = webhooks.ParseSchedule(*scheduleFlag); err != nil {
			return fmt.Errorf("webhooks: -%w", err)
		}
	}
	if *workers < 1 || *keyFile == "" || *metadataInterval <= 0 {
		return errors.New("webhooks: -workers must be at least 1, -metadata-interval greater than 0 and -wrapping-key-file is required")
	}
	wrapper, err := signing.LoadWrapper(*keyFile)
	if err != nil {
		return err
	}
	dsn, err := env("GATEWAY_APP_DSN")
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	shutdown, err := telemetry.Setup(ctx, "gateway", os.Stderr)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "sending webhooks", "brokers", *brokers, "allow_private_endpoints", *allowPrivate)
	err = webhooks.Run(ctx, pool, webhooks.Config{
		Brokers: strings.Split(*brokers, ","), Group: *group, Wrapper: wrapper, Clock: clock.System{}, Workers: *workers, AllowPrivate: *allowPrivate,
		MetadataInterval: *metadataInterval, Schedule: schedule,
	})
	flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, shutdown(flush))
}

func runAdmin(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("admin: no command")
	}
	flags := flag.NewFlagSet("gateway admin "+args[0], flag.ContinueOnError)
	restricted, allowPrivate := new(bool), new(bool)
	want := map[string]int{
		"add-endpoint": 2, "list-endpoints": 1, "disable-endpoint": 2, "parked": 1, "replay": 3,
		"add-credential": 3, "list-credentials": 1, "revoke-credential": 1,
	}
	n, ok := want[args[0]]
	if !ok {
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("admin: unknown command %q", args[0])
	}
	if args[0] == "add-endpoint" {
		restricted = flags.Bool("restricted", false, "the endpoint gets the personal fields")
		allowPrivate = flags.Bool("allow-private-endpoints", false, "take http and a private address as well: dev only")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != n {
		return fmt.Errorf("admin %s: %d arguments, want %d", args[0], flags.NArg(), n)
	}
	if strings.HasSuffix(args[0], "-credential") || args[0] == "list-credentials" {
		return runCredentials(ctx, args[0], flags.Args())
	}
	tenantID, err := id.Parse(flags.Arg(0))
	if err != nil {
		return fmt.Errorf("admin %s: tenant id: %w", args[0], err)
	}
	dsn, err := env("GATEWAY_APP_DSN")
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	// Staff commands print results, not River's log.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	// Only a new endpoint needs the key that wraps its signing key.
	var wrapper signing.Wrapper
	if args[0] == "add-endpoint" {
		file, err := env("GATEWAY_WRAPPING_KEY_FILE")
		if err != nil {
			return err
		}
		if wrapper, err = signing.LoadWrapper(file); err != nil {
			return err
		}
	}
	queue, err := webhooks.Open(pool, wrapper)
	if err != nil {
		return err
	}
	endpoint := func() (id.ID, error) {
		endpointID, err := id.Parse(flags.Arg(1))
		if err != nil {
			return endpointID, fmt.Errorf("admin %s: endpoint id: %w", args[0], err)
		}
		return endpointID, nil
	}
	switch args[0] {
	case "add-endpoint":
		e, err := queue.AddEndpoint(ctx, clock.System{}, tenantID, flags.Arg(1), *restricted, *allowPrivate)
		if err != nil {
			return err
		}
		fmt.Println(e.ID, e.KeyID, base64.StdEncoding.EncodeToString(e.PublicKey))
	case "list-endpoints":
		endpoints, err := queue.Endpoints(ctx, tenantID)
		if err != nil {
			return err
		}
		for _, e := range endpoints {
			fmt.Printf("%s restricted=%t disabled=%t %s\n", e.ID, e.Restricted, e.Disabled, e.URL)
		}
	case "disable-endpoint":
		endpointID, err := endpoint()
		if err != nil {
			return err
		}
		return queue.DisableEndpoint(ctx, tenantID, endpointID)
	case "parked":
		parked, err := queue.Parked(ctx, tenantID)
		if err != nil {
			return err
		}
		for _, p := range parked {
			fmt.Printf("endpoint=%s stream=%s event=%s type=%s attempts=%d waiting=%d received=%s error=%q\n",
				p.EndpointID, p.StreamKey, p.EventID, p.EventType, p.Attempts, p.Waiting, p.ReceivedAt.UTC().Format(time.RFC3339), p.LastError)
		}
	case "replay":
		endpointID, err := endpoint()
		if err != nil {
			return err
		}
		return queue.Replay(ctx, clock.System{}, tenantID, endpointID, flags.Arg(2))
	}
	return nil
}

// runCredentials is the admin commands on the edge's credentials, which only
// the owner role writes.
func runCredentials(ctx context.Context, command string, args []string) error {
	dsn, err := env("GATEWAY_OWNER_DSN")
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	if command == "revoke-credential" {
		return edge.Revoke(ctx, pool, args[0])
	}
	tenantID, err := id.Parse(args[0])
	if err != nil {
		return fmt.Errorf("admin %s: tenant id: %w", command, err)
	}
	if command == "add-credential" {
		return edge.AddCredential(ctx, pool, args[1], tenantID, strings.Split(args[2], ","))
	}
	credentials, err := edge.Credentials(ctx, pool, tenantID)
	for _, c := range credentials {
		revoked := "-"
		if c.RevokedAt != nil {
			revoked = c.RevokedAt.UTC().Format(time.RFC3339)
		}
		fmt.Printf("%s scopes=%s created=%s revoked=%s\n", c.Subject, strings.Join(c.Scopes, ","), c.CreatedAt.UTC().Format(time.RFC3339), revoked)
	}
	return err
}

func runEdge(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("gateway edge", flag.ContinueOnError)
	addr := flags.String("addr", cmp.Or(os.Getenv("GATEWAY_EDGE_ADDR"), "127.0.0.1:8083"), "listen address, loopback only")
	issuer := flags.String("oidc-issuer", os.Getenv("GATEWAY_OIDC_ISSUER"), "the identity provider")
	allowPrivate := flags.Bool("allow-private-endpoints", false, "take endpoints that are http or at a private address as well: dev only")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("edge: unexpected argument %q", flags.Arg(0))
	}
	if *issuer == "" {
		return errors.New("edge: -oidc-issuer is required")
	}
	dsn, err := env("GATEWAY_APP_DSN")
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	shutdown, err := telemetry.Setup(ctx, "gateway", os.Stderr)
	if err != nil {
		return err
	}
	file, err := env("GATEWAY_WRAPPING_KEY_FILE") // of the endpoints' signing keys, as the webhooks'
	if err != nil {
		return err
	}
	wrapper, err := signing.LoadWrapper(file)
	if err != nil {
		return err
	}
	err = edge.Run(ctx, pool, edge.Config{Addr: *addr, Issuer: *issuer, Clock: clock.System{}, AllowPrivate: *allowPrivate, Wrapper: wrapper})
	flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, shutdown(flush))
}

func runSimrail(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("gateway simrail", flag.ContinueOnError)
	addr := flags.String("addr", cmp.Or(os.Getenv("GATEWAY_SIMRAIL_ADDR"), "127.0.0.1:8084"), "listen address, loopback only")
	brokers := flags.String("brokers", cmp.Or(os.Getenv("GATEWAY_BROKERS"), "localhost:19092"), "Kafka seed brokers, comma-separated")
	core := coreFlags(flags)
	asset := flags.String("asset", cmp.Or(os.Getenv("GATEWAY_SIMRAIL_ASSET"), "EUR"), "the code of the rail's asset")
	entity := flags.String("entity", cmp.Or(os.Getenv("GATEWAY_SIMRAIL_ENTITY"), "MAIN"), "the code of the entity it settles for")
	group := flags.String("group", cmp.Or(os.Getenv("GATEWAY_SIMRAIL_GROUP"), simrail.DefaultGroup), "consumer group, one per Gateway database")
	metadataInterval := flags.Duration("metadata-interval", simrail.DefaultMetadataInterval, "how often the broker is asked for new topics")
	stepRetry := flags.Duration("step-retry", simrail.DefaultStepRetry, "how long a message waits for the one it follows before it looks again")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("simrail: unexpected argument %q", flags.Arg(0))
	}
	if *metadataInterval <= 0 || *stepRetry <= 0 {
		return errors.New("simrail: the intervals must be greater than 0")
	}
	coreClient, err := core()
	if err != nil {
		return fmt.Errorf("simrail: %w", err)
	}
	dsn, err := env("GATEWAY_APP_DSN")
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	shutdown, err := telemetry.Setup(ctx, "gateway", os.Stderr)
	if err != nil {
		return err
	}
	err = simrail.Run(ctx, pool, simrail.Config{
		Addr: *addr, Brokers: strings.Split(*brokers, ","), Group: *group, Core: coreClient,
		Asset: *asset, Entity: *entity, Clock: clock.System{}, StepRetry: *stepRetry, MetadataInterval: *metadataInterval,
	})
	flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, shutdown(flush))
}

// coreFlags adds the flags of Core's listener for services and returns what
// makes the client from them, once they are parsed.
func coreFlags(flags *flag.FlagSet) func() (corev1connect.CoreServiceClient, error) {
	coreURL := flags.String("core-url", os.Getenv("GATEWAY_CORE_URL"), "Core's listener for services")
	tlsCA := flags.String("core-tls-ca", os.Getenv("GATEWAY_CORE_TLS_CA"), "PEM file with the CA of Core's certificate")
	tlsCert := flags.String("core-tls-cert", os.Getenv("GATEWAY_CORE_TLS_CERT"), "PEM file with the Gateway's certificate")
	tlsKey := flags.String("core-tls-key", os.Getenv("GATEWAY_CORE_TLS_KEY"), "PEM file with its key")
	return func() (corev1connect.CoreServiceClient, error) {
		files, err := mtls.Optional(*tlsCA, *tlsCert, *tlsKey)
		if err != nil {
			return nil, err
		}
		if *coreURL == "" || files == nil {
			return nil, errors.New("-core-url and the three -core-tls files are required")
		}
		tlsConfig, err := files.Client()
		if err != nil {
			return nil, err
		}
		client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true}}
		return coreclient.New(client, *coreURL), nil
	}
}

func runSynthetic(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("gateway synthetic", flag.ContinueOnError)
	addr := flags.String("addr", cmp.Or(os.Getenv("GATEWAY_SYNTHETIC_ADDR"), "127.0.0.1:8087"), "listen address of the endpoint")
	tenantFlag := flags.String("tenant", os.Getenv("GATEWAY_SYNTHETIC_TENANT"), "the test tenant's id")
	account := flags.String("account", os.Getenv("GATEWAY_SYNTHETIC_ACCOUNT"), "the account's id")
	webhookKey := flags.String("webhook-key", os.Getenv("GATEWAY_SYNTHETIC_WEBHOOK_KEY"), "the public key that signs deliveries, in base64")
	amount := flags.String("amount", cmp.Or(os.Getenv("GATEWAY_SYNTHETIC_AMOUNT"), "1"), "of each posting, in the asset's smallest unit")
	interval := flags.Duration("interval", synthetic.DefaultInterval, "from one round to the next")
	timeout := flags.Duration("timeout", synthetic.DefaultTimeout, "how long an event may take to arrive")
	rounds := flags.Int("rounds", 0, "end after that many rounds, with an error if one failed; 0: never")
	core := coreFlags(flags)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("synthetic: unexpected argument %q", flags.Arg(0))
	}
	tenantID, err := id.Parse(*tenantFlag)
	if err != nil {
		return fmt.Errorf("synthetic: -tenant: %w", err)
	}
	key, err := base64.StdEncoding.DecodeString(*webhookKey)
	if err != nil {
		return errors.New("synthetic: -webhook-key is not base64")
	}
	coreClient, err := core()
	if err != nil {
		return fmt.Errorf("synthetic: %w", err)
	}
	shutdown, err := telemetry.Setup(ctx, "gateway", os.Stderr)
	if err != nil {
		return err
	}
	err = synthetic.Run(ctx, synthetic.Config{
		Addr: *addr, Core: coreClient, TenantID: tenantID, AccountID: *account, Amount: *amount, Key: key,
		Clock: clock.System{}, Interval: *interval, Timeout: *timeout, Rounds: *rounds,
	})
	flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, shutdown(flush))
}

func runHooks(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("gateway hooks", flag.ContinueOnError)
	addr := flags.String("addr", cmp.Or(os.Getenv("GATEWAY_HOOKS_ADDR"), "127.0.0.1:8088"), "listen address")
	tlsCA := flags.String("tls-ca", os.Getenv("GATEWAY_HOOKS_TLS_CA"), "PEM file with the CA of the callers' certificates")
	tlsCert := flags.String("tls-cert", os.Getenv("GATEWAY_HOOKS_TLS_CERT"), "PEM file with the Gateway's certificate")
	tlsKey := flags.String("tls-key", os.Getenv("GATEWAY_HOOKS_TLS_KEY"), "PEM file with its key")
	allowList := flags.String("allow", cmp.Or(os.Getenv("GATEWAY_HOOKS_ALLOW"), "core=PreCommit"), "caller=Operation;caller=...")
	deny := flags.String("deny", os.Getenv("GATEWAY_SIMSCREEN_DENY"), "the names the simulated screening denies, comma-separated")
	fraudTypes := flags.String("fraud-types", os.Getenv("GATEWAY_FRAUD_TYPES"), "the type codes of payments out that the fraud scorer decides on, comma-separated; empty: no scorer")
	fraudShadow := flags.Bool("fraud-shadow", false, "the fraud scorer scores and records, and allows whatever the score")
	brokers := flags.String("brokers", cmp.Or(os.Getenv("GATEWAY_BROKERS"), "localhost:19092"), "Kafka seed brokers of the fraud scorer's events, comma-separated")
	group := flags.String("fraud-group", cmp.Or(os.Getenv("GATEWAY_FRAUD_GROUP"), fraud.DefaultGroup), "consumer group of the fraud scorer, one per Gateway database")
	metadataInterval := flags.Duration("metadata-interval", webhooks.DefaultMetadataInterval, "how often the broker is asked for new topics")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("hooks: unexpected argument %q", flags.Arg(0))
	}
	if *metadataInterval <= 0 {
		return errors.New("hooks: -metadata-interval must be greater than 0")
	}
	files, err := mtls.Optional(*tlsCA, *tlsCert, *tlsKey)
	if err != nil {
		return err
	}
	if files == nil {
		return errors.New("hooks: the three -tls files are required")
	}
	allow, err := mtls.ParseAllow(*allowList)
	if err != nil {
		return err
	}
	shutdown, err := telemetry.Setup(ctx, "gateway", os.Stderr)
	if err != nil {
		return err
	}
	hook := hookhost.Simulated(strings.Split(*deny, ","))
	// The host and the scorer's consumer: when one ends, so does the other.
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	consume := func() error { <-ctx.Done(); return nil } // no scorer: nothing to read
	if *fraudTypes != "" {
		dsn, err := env("GATEWAY_APP_DSN")
		if err != nil {
			return err
		}
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			return err
		}
		defer pool.Close()
		scorer := fraud.New(pool, fraud.Config{Clock: clock.System{}, Types: strings.Split(*fraudTypes, ","), Shadow: *fraudShadow})
		hook = hookhost.First(hook, scorer.Hook)
		consume = func() error { return scorer.Run(ctx, strings.Split(*brokers, ","), *group, *metadataInterval) }
	}
	consumed := make(chan error, 1)
	go func() {
		defer stop()
		consumed <- consume()
	}()
	err = hookhost.Run(ctx, hookhost.Config{Addr: *addr, TLS: *files, Allow: allow, Hook: hook})
	stop()
	err = errors.Join(err, <-consumed)
	flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, shutdown(flush))
}

func runRelay(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("gateway relay", flag.ContinueOnError)
	brokers := flags.String("brokers", cmp.Or(os.Getenv("GATEWAY_BROKERS"), "localhost:19092"), "Kafka seed brokers, comma-separated")
	partitions := flags.Int("partitions", envInt("GATEWAY_PARTITIONS", relay.DefaultPartitions), "partitions of a new topic")
	replicas := flags.Int("replicas", envInt("GATEWAY_REPLICAS", 0), "replication factor of a new topic; 0: the broker's default")
	interval, err := time.ParseDuration(cmp.Or(os.Getenv("GATEWAY_STATUS_INTERVAL"), relay.DefaultStatusInterval.String()))
	if err != nil {
		return fmt.Errorf("GATEWAY_STATUS_INTERVAL: %w", err)
	}
	statusInterval := flags.Duration("status-interval", interval, "how often the position is confirmed to Postgres")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("relay: unexpected argument %q", flags.Arg(0))
	}
	if *partitions < 1 || *replicas < 0 || *statusInterval <= 0 {
		return errors.New("relay: -partitions must be at least 1, -replicas not negative and -status-interval greater than 0")
	}
	cfg := relay.Config{
		Brokers: strings.Split(*brokers, ","), Partitions: int32(*partitions), Replicas: int16(*replicas), StatusInterval: *statusInterval,
	}
	for name, to := range map[string]*string{"GATEWAY_LEDGER_RELAY_DSN": &cfg.LedgerDSN, "GATEWAY_CORE_RELAY_DSN": &cfg.CoreDSN, "GATEWAY_RELAY_DSN": &cfg.GatewayDSN} {
		if *to = os.Getenv(name); *to == "" {
			return fmt.Errorf("%s is not set", name)
		}
	}
	shutdown, err := telemetry.Setup(ctx, "gateway", os.Stderr)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "relaying", "brokers", *brokers)
	err = relay.Run(ctx, cfg)
	flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(err, shutdown(flush))
}

// envInt reads a number from the environment. A value that is not one is
// refused by the flag's check, as 0 or less.
func envInt(name string, fallback int) int {
	v := os.Getenv(name)
	if v == "" {
		return fallback
	}
	var n int
	if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
		return -1
	}
	return n
}
