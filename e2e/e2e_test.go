// Package e2e runs Core against a real Ledger, each on its own database.
// These are the contract tests between the two: a change to either side
// that breaks the other fails here. Every test ends with the Ledger's
// invariant checks.
package e2e

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	"github.com/raphi011/cbs/api/gen/cbs/ledger/v1/ledgerv1connect"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/core/coretest"
	ledgerapp "github.com/raphi011/cbs/ledger/app"
	"github.com/raphi011/cbs/ledger/ledgertest"
	"github.com/raphi011/cbs/platform/fieldcrypt"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/tenant"
)

var ctx = context.Background()

// link is the connection from Core to the Ledger, with faults.
type link struct {
	http  *http.Client // presents Core's certificate
	fault atomic.Value // "", loseRequest or loseResponse
}

const (
	loseRequest  = "the request never reaches the Ledger"
	loseResponse = "the Ledger commits, its answer never reaches Core"
)

func (l *link) Do(req *http.Request) (*http.Response, error) {
	fault, _ := l.fault.Load().(string)
	if fault == loseRequest {
		return nil, errors.New(fault)
	}
	resp, err := l.http.Do(req)
	if err == nil && fault == loseResponse {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return nil, errors.New(fault)
	}
	return resp, err
}

type env struct {
	t      *testing.T
	tenant id.ID
	link   *link
	core   *coreapp.App
	c      corev1connect.CoreServiceClient
	ledger ledgerv1connect.LedgerServiceClient // straight to the Ledger, to check what Core did there
	keys   int
}

func withTenant(tenantID *id.ID) connect.ClientOption {
	return connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set(tenant.Header, tenantID.String())
			return next(ctx, req)
		}
	}))
}

// tlsClient presents the certificate WriteDevCA made for name.
func tlsClient(t *testing.T, dir, name string) *http.Client {
	t.Helper()
	cfg, err := mtls.DevFiles(dir, name).Client()
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true}}
}

// newEnv starts a Ledger and a Core on fresh databases, with one tenant that
// is bootstrapped. The Ledger serves over mutual TLS: Core may call what it
// says it calls, the tests everything. Recovery runs only when a test calls
// it.
func newEnv(t *testing.T) *env {
	t.Helper()
	d := ledgertest.New(t)
	dir := t.TempDir()
	if err := mtls.WriteDevCA(dir, "ledger", "core", "test"); err != nil {
		t.Fatal(err)
	}
	ledgerTLS := mtls.DevFiles(dir, "ledger")
	e := &env{t: t, tenant: d.NewTenant(t), link: &link{http: tlsClient(t, dir, "core")}}

	keyFile := filepath.Join(dir, "root.key")
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(make([]byte, 32))), 0o600); err != nil {
		t.Fatal(err)
	}
	ledger, err := ledgerapp.New(ctx, ledgerapp.Config{
		DSN: ledgertest.DSN(d.Name, "ledger_app"), Addr: "127.0.0.1:0", Clock: d.Clock,
		Keys:        fieldcrypt.Static{CurrentID: "k1", Keys: map[string][]byte{"k1": make([]byte, fieldcrypt.KeySize)}},
		RootKeyFile: keyFile, RootDir: filepath.Join(dir, "roots"),
		TLS: &ledgerTLS, Allow: mtls.Allow{"core": coreapp.LedgerOperations, "test": {"*"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ledgerURL := "https://" + ledger.Addr()

	database := coretest.New(t)
	e.core, err = coreapp.New(ctx, coreapp.Config{
		DSN: coretest.DSN(database, "core_app"), Addr: "127.0.0.1:0", LedgerURL: ledgerURL,
		LedgerHTTP: e.link, Clock: d.Clock,
	})
	if err != nil {
		t.Fatal(err)
	}

	run, stop := context.WithCancel(ctx)
	var running sync.WaitGroup
	running.Go(func() {
		if err := ledger.Run(run); err != nil {
			t.Errorf("ledger: %v", err)
		}
	})
	running.Go(func() {
		if err := e.core.Run(run); err != nil {
			t.Errorf("core: %v", err)
		}
	})
	t.Cleanup(func() {
		if err := ledger.CheckInvariants(ctx); err != nil {
			t.Errorf("ledger invariants: %v", err)
		}
		stop()
		running.Wait()
	})
	err = coreapp.BootstrapTenant(ctx, coreapp.Bootstrap{
		OwnerDSN: coretest.DSN(database, "core_owner"), AppDSN: coretest.DSN(database, "core_app"),
		LedgerURL: ledgerURL, LedgerHTTP: e.link.http, Clock: d.Clock, TenantID: e.tenant,
	})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	e.c = corev1connect.NewCoreServiceClient(http.DefaultClient, "http://"+e.core.Addr(), withTenant(&e.tenant))
	e.ledger = ledgerv1connect.NewLedgerServiceClient(tlsClient(t, dir, "test"), ledgerURL, withTenant(&e.tenant))
	return e
}

func (e *env) meta() *corev1.CommandMeta {
	e.keys++
	return &corev1.CommandMeta{IdempotencyKey: "key-" + strconv.Itoa(e.keys), Actor: "test", CorrelationId: "corr"}
}

func call[Req, Resp any](t *testing.T, fn func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error), req *Req) *Resp {
	t.Helper()
	resp, err := fn(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("%T: %v", req, err)
	}
	return resp.Msg
}

func codeOf[Req, Resp any](fn func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error), req *Req) connect.Code {
	_, err := fn(ctx, connect.NewRequest(req))
	if err == nil {
		return 0
	}
	return connect.CodeOf(err)
}

func (e *env) open() string {
	e.t.Helper()
	resp := call(e.t, e.c.OpenAccount, &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount})
	if resp.RejectionReason != "" || resp.AccountId == "" {
		e.t.Fatalf("open account: %v", resp)
	}
	return resp.AccountId
}

func (e *env) post(typeCode, account, amount string) *corev1.PostTransactionRequest {
	return &corev1.PostTransactionRequest{Meta: e.meta(), TypeCode: typeCode, AccountId: account, Amount: amount}
}

func (e *env) wantBooked(account, want string) {
	e.t.Helper()
	if got := call(e.t, e.c.GetBalance, &corev1.GetBalanceRequest{AccountId: account}).Balance; got.Booked != want || got.Available != want {
		e.t.Errorf("balance of %s: booked %s, available %s, want %s", account, got.Booked, got.Available, want)
	}
}

func (e *env) entries(account string) []*corev1.Entry {
	e.t.Helper()
	return call(e.t, e.c.ListTransactions, &corev1.ListTransactionsRequest{AccountId: account}).Entries
}

func (e *env) recover(want int) {
	e.t.Helper()
	if n, err := e.core.Recover(ctx, 0); err != nil || n != want {
		e.t.Errorf("recovery completed %d intents (%v), want %d", n, err, want)
	}
}
