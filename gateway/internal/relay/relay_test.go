package relay

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/raphi011/cbs/core/coretest"
	"github.com/raphi011/cbs/gateway/gatewaytest"
	"github.com/raphi011/cbs/ledger/ledgertest"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
	"github.com/raphi011/cbs/platform/testdb"
)

// The lag is small while the relay follows the log, also when nothing is
// written, and grows for the source whose events the broker does not take.
// The kill-and-restart test of the relay is e2e.TestRelay.
func TestLag(t *testing.T) {
	ctx := context.Background()
	ledgerDB, coreDB, gatewayDB := ledgertest.New(t), coretest.New(t), gatewaytest.New(t)
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	lag := func(source string) (seconds float64, known bool) {
		t.Helper()
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(ctx, &rm); err != nil {
			t.Fatal(err)
		}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != "gateway.relay.lag" {
					continue
				}
				for _, p := range m.Data.(metricdata.Gauge[float64]).DataPoints {
					if v, _ := p.Attributes.Value("source"); v.AsString() == source {
						return p.Value, true
					}
				}
			}
		}
		return 0, false
	}

	// A broker that takes a connection and never answers.
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	go func() {
		for {
			conn, err := silent.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
		}
	}()

	start := func() (stopIt func()) {
		run, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- Run(run, Config{
				LedgerDSN: ledgertest.DSN(ledgerDB.Name, "ledger_relay"), CoreDSN: coretest.DSN(coreDB, "core_relay"),
				GatewayDSN:     gatewaytest.DSN(gatewayDB, "gateway_relay"),
				Brokers:        []string{silent.Addr().String()},
				StatusInterval: 50 * time.Millisecond,
			})
		}()
		var once sync.Once
		return func() {
			once.Do(func() {
				cancel()
				if err := <-done; err != nil {
					t.Errorf("a relay that is told to stop: %v", err)
				}
			})
		}
	}
	stopFirst := start()
	// Before the databases are dropped: a slot in use keeps its database.
	t.Cleanup(stopFirst)

	following := func() bool {
		for _, source := range []string{"ledger", "core", "gateway"} {
			if seconds, known := lag(source); !known || seconds > 1 || seconds < -1 {
				return false
			}
		}
		return true
	}
	for deadline := time.Now().Add(10 * time.Second); !following(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			ledgerLag, _ := lag("ledger")
			coreLag, _ := lag("core")
			t.Fatalf("the lag while nothing is written: ledger %v s, core %v s, want both known and under a second", ledgerLag, coreLag)
		}
	}

	// An event of Core that the broker never confirms.
	c := clock.NewTest(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	tenantID := id.New(c)
	router := tenant.Router{Default: testdb.Pool(t, coretest.DSN(coreDB, "core_app"))}
	err = router.InTx(tenant.With(ctx, tenantID), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO outbox VALUES ($1, $2, $3, 'account.closed', $4, 1, '\\x00')", tenantID, c.Now(), id.New(c), id.New(c))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if seconds, _ := lag("core"); seconds < 1.5 {
		t.Errorf("the lag of core is %v s two seconds after an event the broker does not take", seconds)
	}
	if seconds, _ := lag("ledger"); seconds > 1 {
		t.Errorf("the lag of the ledger is %v s while it follows the log", seconds)
	}

	// A relay that starts behind does not know how far: it has no value for
	// that source until it has published, and never a small one.
	stopFirst()
	t.Cleanup(start())
	time.Sleep(time.Second)
	if seconds, known := lag("core"); known {
		t.Errorf("the lag of core is %v s after a start with an event the broker does not take, want no value", seconds)
	}
	if seconds, known := lag("ledger"); !known || seconds > 1 {
		t.Errorf("the lag of the ledger after the restart: %v s, known %t", seconds, known)
	}
}
