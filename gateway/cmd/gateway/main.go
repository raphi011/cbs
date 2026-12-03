// Command gateway is the Gateway service binary.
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
	"strings"
	"syscall"
	"time"

	"github.com/raphi011/cbs/gateway/internal/relay"
	"github.com/raphi011/cbs/platform/fieldcrypt"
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
               GATEWAY_FIELD_KEYS        the Ledger's keys for personal metadata
                                         fields, as id:hex,id:hex
             Telemetry is exported when OTEL_EXPORTER_OTLP_ENDPOINT is set.
             gateway.relay.lag, in seconds per source, is the alert signal:
             alert above a threshold, and when there is no value.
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
	if len(args) == 0 || args[0] != "relay" {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("unknown command")
	}
	flags := flag.NewFlagSet("gateway relay", flag.ContinueOnError)
	brokers := flags.String("brokers", cmp.Or(os.Getenv("GATEWAY_BROKERS"), "localhost:19092"), "Kafka seed brokers, comma-separated")
	partitions := flags.Int("partitions", envInt("GATEWAY_PARTITIONS", relay.DefaultPartitions), "partitions of a new topic")
	replicas := flags.Int("replicas", envInt("GATEWAY_REPLICAS", 0), "replication factor of a new topic; 0: the broker's default")
	interval, err := time.ParseDuration(cmp.Or(os.Getenv("GATEWAY_STATUS_INTERVAL"), relay.DefaultStatusInterval.String()))
	if err != nil {
		return fmt.Errorf("GATEWAY_STATUS_INTERVAL: %w", err)
	}
	statusInterval := flags.Duration("status-interval", interval, "how often the position is confirmed to Postgres")
	if err := flags.Parse(args[1:]); err != nil {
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
	for name, to := range map[string]*string{"GATEWAY_LEDGER_RELAY_DSN": &cfg.LedgerDSN, "GATEWAY_CORE_RELAY_DSN": &cfg.CoreDSN} {
		if *to = os.Getenv(name); *to == "" {
			return fmt.Errorf("%s is not set", name)
		}
	}
	keys, err := fieldcrypt.ParseKeys("GATEWAY_FIELD_KEYS", os.Getenv("GATEWAY_FIELD_KEYS"))
	if err != nil {
		return err
	}
	cfg.Keys = keys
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
