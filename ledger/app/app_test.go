package app_test

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/api/gen/cbs/ledger/v1/ledgerv1connect"
	"github.com/raphi011/cbs/ledger/app"
	"github.com/raphi011/cbs/ledger/internal/chain"
	"github.com/raphi011/cbs/ledger/internal/monitor"
	"github.com/raphi011/cbs/ledger/ledgertest"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/tenant"
)

var ctx = context.Background()

func call[Req, Resp any](t *testing.T, fn func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error), tenantID id.ID, req *Req) *Resp {
	t.Helper()
	r := connect.NewRequest(req)
	r.Header().Set(tenant.Header, tenantID.String())
	resp, err := fn(ctx, r)
	if err != nil {
		t.Fatalf("%T: %v", req, err)
	}
	return resp.Msg
}

// eventually polls until ok, for what the App's background jobs do.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func rootKeyFile(t *testing.T) (path string, signer chain.KeySigner) {
	t.Helper()
	seed := make([]byte, 32)
	path = filepath.Join(t.TempDir(), "root.key")
	if err := os.WriteFile(path, []byte(hex.EncodeToString(seed)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	signer, err := chain.NewKeySigner(seed)
	if err != nil {
		t.Fatal(err)
	}
	return path, signer
}

// The running App serves the API, expires holds, cuts signed roots into the
// sink and counts the monitor's passes by result.
func TestRun(t *testing.T) {
	d := ledgertest.New(t)
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	passes := func(result string) (n int64) {
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(ctx, &rm); err != nil {
			t.Fatal(err)
		}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != "ledger.monitor.passes" {
					continue
				}
				for _, p := range m.Data.(metricdata.Sum[int64]).DataPoints {
					if v, _ := p.Attributes.Value("result"); v.AsString() == result {
						n += p.Value
					}
				}
			}
		}
		return n
	}

	keyFile, signer := rootKeyFile(t)
	rootDir := t.TempDir()
	a, err := app.New(ctx, app.Config{
		DSN: ledgertest.DSN(d.Name, "ledger_app"), Addr: "127.0.0.1:0", RootKeyFile: keyFile, RootDir: rootDir, Clock: d.Clock,
		ExpiryInterval: 10 * time.Millisecond, RootInterval: 10 * time.Millisecond, MonitorInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- a.Run(runCtx) }()
	defer stop()

	tenantID, err := app.CreateTenant(ctx, ledgertest.DSN(d.Name, "ledger_owner"), d.Clock)
	if err != nil {
		t.Fatal(err)
	}
	c := ledgerv1connect.NewLedgerServiceClient(http.DefaultClient, "http://"+a.Addr())
	key := 0
	meta := func() *ledgerv1.CommandMeta {
		key++
		return &ledgerv1.CommandMeta{IdempotencyKey: "k" + string(rune('a'+key)), Actor: "test", IssuedAt: timestamppb.New(d.Clock.Now())}
	}
	calendar := call(t, c.CreateCalendar, tenantID, &ledgerv1.CreateCalendarRequest{Meta: meta(), CurrentBusinessDate: "2026-01-15"}).CalendarId
	entity := call(t, c.CreateEntity, tenantID, &ledgerv1.CreateEntityRequest{Meta: meta(), Code: "E1"}).EntityId
	asset := call(t, c.CreateAsset, tenantID, &ledgerv1.CreateAssetRequest{
		Meta: meta(), Code: "EUR", Class: ledgerv1.AssetClass_ASSET_CLASS_FIAT, Scale: 2,
		CalendarId: calendar,
	}).AssetId
	open := func(checked bool) string {
		return call(t, c.OpenAccount, tenantID, &ledgerv1.OpenAccountRequest{Meta: meta(), EntityId: entity, AssetId: asset, Checked: checked, NormalSide: ledgerv1.Direction_DIRECTION_CREDIT}).AccountId
	}
	internal, customer := open(false), open(true)
	posting := func(account string, direction ledgerv1.Direction) *ledgerv1.PostingInput {
		return &ledgerv1.PostingInput{AccountId: account, EntityId: entity, AssetId: asset, Direction: direction, Amount: "100"}
	}
	// A personal field.
	call(t, c.DefineMetadataField, tenantID, &ledgerv1.DefineMetadataFieldRequest{
		Meta: meta(), Field: "name", Type: ledgerv1.MetadataType_METADATA_TYPE_STRING, Classification: ledgerv1.Classification_CLASSIFICATION_PERSONAL,
	})
	post := call(t, c.PostTransaction, tenantID, &ledgerv1.PostTransactionRequest{Meta: meta(), TypeCode: "DEPOSIT", Postings: []*ledgerv1.PostingInput{
		posting(internal, ledgerv1.Direction_DIRECTION_DEBIT), posting(customer, ledgerv1.Direction_DIRECTION_CREDIT),
	}, Metadata: map[string]string{"name": "Ada"}})
	if post.RejectionReason != "" {
		t.Fatalf("posting rejected: %s", post.RejectionReason)
	}

	// The same listener speaks gRPC, over HTTP/2 without TLS.
	h2c := new(http.Protocols)
	h2c.SetUnencryptedHTTP2(true)
	grpc := ledgerv1connect.NewLedgerServiceClient(&http.Client{Transport: &http.Transport{Protocols: h2c}}, "http://"+a.Addr(), connect.WithGRPC())
	if got := call(t, grpc.GetBalances, tenantID, &ledgerv1.GetBalancesRequest{AccountIds: []string{customer}}).Balances[0].Booked; got != "100" {
		t.Fatalf("booked over gRPC is %q, want 100", got)
	}

	// Hold expiry: the hold is open until the clock passes expires_at.
	hold := call(t, c.CreateHold, tenantID, &ledgerv1.CreateHoldRequest{
		Meta: meta(), AccountId: customer, Kind: ledgerv1.HoldKind_HOLD_KIND_AUTHORISATION, Amount: "40",
		ExpiresAt: timestamppb.New(d.Clock.Now().Add(time.Minute)),
	})
	if hold.RejectionReason != "" || hold.Balance.Available != "60" {
		t.Fatalf("hold: %v", hold)
	}
	d.Clock.Advance(2 * time.Minute)
	eventually(t, "the hold to expire", func() bool {
		b := call(t, c.GetBalances, tenantID, &ledgerv1.GetBalancesRequest{AccountIds: []string{customer}}).Balances[0]
		return b.PendingDebit == "0" && b.Available == "100"
	})

	// Root cuts: a root that covers the posting is in the sink, signed with
	// the configured key.
	eventually(t, "a signed root with both accounts at seq 1", func() bool {
		files, _ := filepath.Glob(filepath.Join(rootDir, tenantID.String(), "*.json"))
		for _, file := range files {
			var root chain.Root
			if b, err := os.ReadFile(file); err != nil || json.Unmarshal(b, &root) != nil {
				continue // being written
			}
			if len(root.Manifest) == 2 && root.Manifest[0].LastSeq == 1 && root.Manifest[1].LastSeq == 1 {
				if err := root.Verify(signer.Public()); err != nil {
					t.Fatalf("root %s: %v", file, err)
				}
				return true
			}
		}
		return false
	})

	// Monitor: passes are ok until a balance is damaged, then violations.
	// The damage is one that only the check of sampled accounts finds.
	eventually(t, "an ok pass of the monitor", func() bool { return passes("ok") > 0 })
	if n := passes("violation") + passes("error"); n != 0 {
		t.Fatalf("%d passes of the monitor failed on an intact ledger", n)
	}
	if _, err := ledgertest.Exec(d.Owner, tenantID, "UPDATE balances SET pending_debit = pending_debit + 1 WHERE account_id = $1", customer); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a violation pass of the monitor", func() bool { return passes("violation") > 0 })
	if n := passes("error"); n != 0 {
		t.Fatalf("%d passes counted as error, want violation", n)
	}

	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
	if conn, err := net.Dial("tcp", a.Addr()); err == nil {
		_ = conn.Close()
		t.Error("still listening after Run returned")
	}
}

func TestNewRefuses(t *testing.T) {
	d := ledgertest.New(t)
	keyFile, _ := rootKeyFile(t)
	good := app.Config{DSN: ledgertest.DSN(d.Name, "ledger_app"), Addr: "127.0.0.1:0", RootKeyFile: keyFile, RootDir: t.TempDir()}
	a, err := app.New(ctx, good)
	if err != nil {
		t.Fatalf("good configuration: %v", err)
	}
	a.Close()
	tlsDir := t.TempDir()
	if err := mtls.WriteDevCA(tlsDir, 24*time.Hour, "ledger"); err != nil {
		t.Fatal(err)
	}
	tlsFiles := mtls.DevFiles(tlsDir, "ledger")
	for name, change := range map[string]func(*app.Config){
		"all interfaces":   func(c *app.Config) { c.Addr = "0.0.0.0:0" },
		"no host":          func(c *app.Config) { c.Addr = ":0" },
		"other host":       func(c *app.Config) { c.Addr = "192.0.2.1:0" },
		"no root key file": func(c *app.Config) { c.RootKeyFile = "" },
		"bad root key":     func(c *app.Config) { c.RootKeyFile = filepath.Join(t.TempDir(), "missing") },
		"no root dir":      func(c *app.Config) { c.RootDir = "" },
		"no database":      func(c *app.Config) { c.DSN = "" },
		// Transport: a caller has a name only with TLS, and TLS needs a list.
		"TLS without an allow-list": func(c *app.Config) { c.TLS = &tlsFiles },
		"an allow-list without TLS": func(c *app.Config) { c.Allow = mtls.Allow{"core": {"*"}} },
		"TLS without a certificate": func(c *app.Config) {
			c.TLS, c.Allow = &mtls.Files{CA: tlsFiles.CA, Cert: tlsFiles.Key, Key: tlsFiles.Key}, mtls.Allow{"core": {"*"}}
		},
		"no monitor database": func(c *app.Config) { c.MonitorDSN = ledgertest.DSN("no_such_database", "ledger_app") },
	} {
		cfg := good
		change(&cfg)
		if a, err := app.New(ctx, cfg); err == nil {
			a.Close()
			t.Errorf("%s: accepted", name)
		}
	}
}

// start runs an App until the test ends.
func start(t *testing.T, cfg app.Config) *app.App {
	t.Helper()
	a, err := app.New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- a.Run(runCtx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	return a
}

// With TLS the Ledger may listen on every interface: it serves only a
// caller with a certificate of its CA, and only the operations on that
// caller's list.
func TestTLS(t *testing.T) {
	d := ledgertest.New(t)
	keyFile, _ := rootKeyFile(t)
	dir, otherCA := t.TempDir(), t.TempDir()
	if err := errors.Join(mtls.WriteDevCA(dir, 24*time.Hour, "ledger", "core", "stranger"), mtls.WriteDevCA(otherCA, 24*time.Hour, "core")); err != nil {
		t.Fatal(err)
	}
	files := mtls.DevFiles(dir, "ledger")
	a := start(t, app.Config{
		DSN: ledgertest.DSN(d.Name, "ledger_app"), Addr: "0.0.0.0:0", RootKeyFile: keyFile, RootDir: t.TempDir(), Clock: d.Clock,
		TLS: &files, Allow: mtls.Allow{"core": {"CreateCalendar", "GetBalances"}},
	})
	_, port, _ := net.SplitHostPort(a.Addr())
	tenantID, err := app.CreateTenant(ctx, ledgertest.DSN(d.Name, "ledger_owner"), d.Clock)
	if err != nil {
		t.Fatal(err)
	}

	// client calls as name with a certificate from caDir; "" presents none.
	client := func(caDir, name string, opts ...connect.ClientOption) ledgerv1connect.LedgerServiceClient {
		cfg, err := mtls.DevFiles(dir, "core").Client()
		if err != nil {
			t.Fatal(err)
		}
		cfg.Certificates = nil
		if name != "" {
			f := mtls.DevFiles(caDir, name)
			cert, err := tls.LoadX509KeyPair(f.Cert, f.Key)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Certificates = []tls.Certificate{cert}
		}
		return ledgerv1connect.NewLedgerServiceClient(&http.Client{Transport: &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true}}, "https://127.0.0.1:"+port, opts...)
	}
	calendar := func(c ledgerv1connect.LedgerServiceClient, key string) connect.Code {
		req := connect.NewRequest(&ledgerv1.CreateCalendarRequest{Meta: &ledgerv1.CommandMeta{IdempotencyKey: key, Actor: "test", IssuedAt: timestamppb.New(d.Clock.Now())}, CurrentBusinessDate: "2026-01-15"})
		req.Header().Set(tenant.Header, tenantID.String())
		_, err := c.CreateCalendar(ctx, req)
		if err == nil {
			return 0
		}
		return connect.CodeOf(err)
	}
	core := client(dir, "core")
	for what, got := range map[string]connect.Code{
		"no certificate":                   calendar(client(dir, ""), "none"),
		"a certificate of another CA":      calendar(client(otherCA, "core"), "other"),
		"a caller that is not on the list": calendar(client(dir, "stranger"), "stranger"),
	} {
		// TLS 1.3 checks the client's certificate after the client's side of
		// the handshake is done. The client reads the alert (unavailable), or
		// its request write loses to the server's close: a broken pipe, which
		// connect reports as canceled.
		ok := got == connect.CodeUnavailable || got == connect.CodeCanceled
		if what == "a caller that is not on the list" {
			ok = got == connect.CodePermissionDenied
		}
		if !ok {
			t.Errorf("%s: code %v", what, got)
		}
	}
	if code := calendar(core, "core"); code != 0 {
		t.Fatalf("core creating a calendar: %v", code)
	}
	// An operation that is not on core's list.
	entity := connect.NewRequest(&ledgerv1.CreateEntityRequest{Meta: &ledgerv1.CommandMeta{IdempotencyKey: "entity", Actor: "test", IssuedAt: timestamppb.New(d.Clock.Now())}, Code: "E1"})
	entity.Header().Set(tenant.Header, tenantID.String())
	if _, err := core.CreateEntity(ctx, entity); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("core creating an entity: %v", err)
	}
	// Nothing of the refused calls was executed: the tenant has one calendar.
	if calendars, err := ledgertest.Exec(d.Owner, tenantID, "SELECT 1 FROM calendars"); err != nil || calendars != 1 {
		t.Errorf("%d calendars (%v), want 1", calendars, err)
	}
	// gRPC, now over HTTP/2 with TLS. A query of no accounts is malformed,
	// which only the handler says.
	if _, err := client(dir, "core", connect.WithGRPC()).GetBalances(ctx, connect.NewRequest(&ledgerv1.GetBalancesRequest{})); connect.CodeOf(err) == connect.CodeUnavailable || connect.CodeOf(err) == connect.CodePermissionDenied {
		t.Errorf("gRPC over TLS: %v", err)
	}
}

// The monitor reads the database of MonitorDSN: damage there is a violation,
// though the database the service writes to is intact.
func TestMonitorDatabase(t *testing.T) {
	primary, replica := ledgertest.New(t), ledgertest.New(t)
	keyFile, _ := rootKeyFile(t)
	cfg := app.Config{DSN: ledgertest.DSN(primary.Name, "ledger_app"), Addr: "127.0.0.1:0", RootKeyFile: keyFile, RootDir: t.TempDir(), Clock: primary.Clock}

	// Stands in for a replica that differs: its own tenant, with a balance
	// that no posting explains.
	onReplica := cfg
	onReplica.DSN = ledgertest.DSN(replica.Name, "ledger_app")
	served := start(t, onReplica)
	tenantID, err := app.CreateTenant(ctx, ledgertest.DSN(replica.Name, "ledger_owner"), replica.Clock)
	if err != nil {
		t.Fatal(err)
	}
	c := ledgerv1connect.NewLedgerServiceClient(http.DefaultClient, "http://"+served.Addr())
	meta := func(key string) *ledgerv1.CommandMeta {
		return &ledgerv1.CommandMeta{IdempotencyKey: key, Actor: "test", IssuedAt: timestamppb.New(primary.Clock.Now())}
	}
	calendar := call(t, c.CreateCalendar, tenantID, &ledgerv1.CreateCalendarRequest{Meta: meta("c"), CurrentBusinessDate: "2026-01-15"}).CalendarId
	entity := call(t, c.CreateEntity, tenantID, &ledgerv1.CreateEntityRequest{Meta: meta("e"), Code: "E1"}).EntityId
	asset := call(t, c.CreateAsset, tenantID, &ledgerv1.CreateAssetRequest{
		Meta: meta("a"), Code: "EUR", Class: ledgerv1.AssetClass_ASSET_CLASS_FIAT, Scale: 2,
		CalendarId: calendar,
	}).AssetId
	account := call(t, c.OpenAccount, tenantID, &ledgerv1.OpenAccountRequest{Meta: meta("o"), EntityId: entity, AssetId: asset, NormalSide: ledgerv1.Direction_DIRECTION_CREDIT}).AccountId
	if rows, err := ledgertest.Exec(replica.Owner, tenantID, "UPDATE balances SET booked = booked + 1 WHERE account_id = $1", account); err != nil || rows != 1 {
		t.Fatalf("damage: %d rows, %v", rows, err)
	}

	for monitorDSN, wantViolation := range map[string]bool{"": false, onReplica.DSN: true} {
		cfg.MonitorDSN = monitorDSN
		a, err := app.New(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.CheckInvariants(ctx); errors.Is(err, monitor.ErrViolation) != wantViolation || (err != nil) != wantViolation {
			t.Errorf("monitor database %q: %v, want a violation: %v", monitorDSN, err, wantViolation)
		}
		a.Close()
	}
	// The same pass without a service, as the command runs it.
	if err := app.Check(ctx, cfg.DSN, primary.Clock); err != nil {
		t.Errorf("the intact database: %v", err)
	}
	if err := app.Check(ctx, onReplica.DSN, primary.Clock); !errors.Is(err, monitor.ErrViolation) {
		t.Errorf("the damaged database: %v, want a violation", err)
	}
}
