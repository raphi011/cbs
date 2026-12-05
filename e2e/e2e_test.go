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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	"github.com/raphi011/cbs/api/gen/cbs/ledger/v1/ledgerv1connect"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/core/coretest"
	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/gateway/gatewaytest"
	ledgerapp "github.com/raphi011/cbs/ledger/app"
	"github.com/raphi011/cbs/ledger/ledgertest"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/tenant"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var ctx = context.Background()

// link is the connection from Core to the Ledger, with faults.
type link struct {
	http  *http.Client // presents Core's certificate
	fault atomic.Value // "", loseRequest or loseResponse
	only  atomic.Value // the one operation the fault hits; "": all
}

const (
	loseRequest  = "the request never reaches the Ledger"
	loseResponse = "the Ledger commits, its answer never reaches Core"
)

func (l *link) Do(req *http.Request) (*http.Response, error) {
	fault, _ := l.fault.Load().(string)
	if only, _ := l.only.Load().(string); !strings.HasSuffix(req.URL.Path, "/"+only) && only != "" {
		fault = ""
	}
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

// signIn returns a dev user's token of the Dex from `make up` and its
// subject. One sign-in per user serves all tests.
func signIn(t *testing.T, email string) (token, subject string) {
	t.Helper()
	signIns.Lock()
	defer signIns.Unlock()
	if signIns.done[email] == [2]string{} {
		token, subject, err := devstack.Token(email)
		if err != nil {
			t.Fatal(err)
		}
		signIns.done[email] = [2]string{token, subject}
	}
	return signIns.done[email][0], signIns.done[email][1]
}

var signIns = struct {
	sync.Mutex
	done map[string][2]string
}{done: map[string][2]string{}}

// as is a client of Core with the token of a dev user.
func (e *env) as(email string) corev1connect.CoreServiceClient {
	token, _ := signIn(e.t, email)
	return corev1connect.NewCoreServiceClient(http.DefaultClient, "http://"+e.core.Addr(), connect.WithInterceptors(
		connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				req.Header().Set("Authorization", "Bearer "+token)
				return next(ctx, req)
			}
		})))
}

type env struct {
	t      *testing.T
	tenant id.ID
	// newTenant bootstraps another tenant; setRole gives a dev user a tenant,
	// a role and the entities of the codes, every entity without one.
	newTenant func() id.ID
	feeTenant func(fee, option string)
	setRole   func(email string, tenantID id.ID, role string, entityCodes ...string)
	coreDB    string // Core's database
	gatewayDB string // the Gateway's, once a test needs it
	ledgerDB  string
	link      *link
	core      *coreapp.App
	c         corev1connect.CoreServiceClient // as the maker
	checker   corev1connect.CoreServiceClient
	ledger    ledgerv1connect.LedgerServiceClient // straight to the Ledger, to check what Core did there
	clock     *clock.Test                         // of both services
	keys      int
	certs     string // the directory of the dev CA: a certificate per service
}

// service is a client of Core's listener for the platform's services, with
// the certificate of name and the env's tenant.
func (e *env) service(name string) corev1connect.CoreServiceClient {
	return corev1connect.NewCoreServiceClient(tlsClient(e.t, e.certs, name), "https://"+e.core.ServiceAddr(), withTenant(&e.tenant))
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
// is bootstrapped and has the dev maker and checker as its staff. The Ledger serves over mutual TLS: Core may call what it
// says it calls, the tests everything. The scheduler is started and idle:
// recovery, day close and closures run when a test calls them, unless
// configure shortens the intervals.
func newEnv(t *testing.T, configure ...func(*coreapp.Config)) *env {
	t.Helper()
	d := ledgertest.New(t)
	dir := t.TempDir()
	if err := mtls.WriteDevCA(dir, 24*time.Hour, "ledger", "core", "test", "gateway", "onboarding", "stranger"); err != nil {
		t.Fatal(err)
	}
	ledgerTLS := mtls.DevFiles(dir, "ledger")
	e := &env{t: t, tenant: d.NewTenant(t), link: &link{http: tlsClient(t, dir, "core")}, clock: d.Clock, ledgerDB: d.Name}

	keyFile := filepath.Join(dir, "root.key")
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(make([]byte, 32))), 0o600); err != nil {
		t.Fatal(err)
	}
	ledger, err := ledgerapp.New(ctx, ledgerapp.Config{
		DSN: ledgertest.DSN(d.Name, "ledger_app"), Addr: "127.0.0.1:0", Clock: d.Clock,
		RootKeyFile: keyFile, RootDir: filepath.Join(dir, "roots"),
		TLS: &ledgerTLS, Allow: mtls.Allow{"core": coreapp.LedgerOperations, "test": {"*"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ledgerURL := "https://" + ledger.Addr()

	database := coretest.New(t)
	coreTLS := mtls.DevFiles(dir, "core")
	e.certs = dir
	cfg := coreapp.Config{
		DSN: coretest.DSN(database, "core_app"), Addr: "127.0.0.1:0", LedgerURL: ledgerURL,
		LedgerHTTP: e.link, Clock: d.Clock, OIDCIssuer: devstack.Issuer, OIDCAudience: devstack.ClientID,
		RecoveryInterval: time.Hour, DispatchInterval: time.Hour,
		// The Gateway's rail adapters and the onboarding system come in here.
		ServiceAddr: "127.0.0.1:0", ServiceTLS: &coreTLS,
		ServiceAllow:     mtls.Allow{"gateway": coreapp.RailOperations, "onboarding": coreapp.OnboardingOperations},
		ServiceTypeCodes: mtls.Allow{"gateway": {coreapp.RailTypeCodes}},
	}
	for _, fn := range configure {
		fn(&cfg)
	}
	e.core, err = coreapp.New(ctx, cfg)
	e.coreDB = database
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
		if differences, err := e.core.SuspenseControl(ctx, e.tenant); err != nil || len(differences) > 0 {
			t.Errorf("suspense control: %v %v", differences, err)
		}
		stop()
		running.Wait()
	})
	bootstrap := func(tenantID id.ID, fee, option string) {
		err := coreapp.BootstrapTenant(ctx, coreapp.Bootstrap{
			OwnerDSN: coretest.DSN(database, "core_owner"), AppDSN: coretest.DSN(database, "core_app"),
			LedgerURL: ledgerURL, LedgerHTTP: e.link.http, Clock: d.Clock, TenantID: tenantID,
			MonthlyFee: fee, FeeInsufficientFunds: option,
		})
		if err != nil {
			t.Fatalf("bootstrap: %v", err)
		}
	}
	bootstrap(e.tenant, "", "")
	e.newTenant = func() id.ID {
		tenantID := d.NewTenant(t)
		bootstrap(tenantID, "", "")
		return tenantID
	}
	// The maker and the checker move to a new tenant whose current account
	// has a monthly fee; the tests' clients and queries follow them.
	e.feeTenant = func(fee, option string) {
		tenantID := d.NewTenant(t)
		bootstrap(tenantID, fee, option)
		e.setRole(devstack.Maker, tenantID, "maker")
		e.setRole(devstack.Checker, tenantID, "checker")
		e.tenant = tenantID
	}
	e.setRole = func(email string, tenantID id.ID, role string, entityCodes ...string) {
		_, subject := signIn(t, email)
		if err := coreapp.SetStaffRole(ctx, coretest.DSN(database, "core_owner"), subject, tenantID, role, entityCodes...); err != nil {
			t.Fatal(err)
		}
	}
	e.setRole(devstack.Maker, e.tenant, "maker")
	e.setRole(devstack.Checker, e.tenant, "checker")
	e.c, e.checker = e.as(devstack.Maker), e.as(devstack.Checker)
	e.ledger = ledgerv1connect.NewLedgerServiceClient(tlsClient(t, dir, "test"), ledgerURL, withTenant(&e.tenant))
	return e
}

// gatewayDatabase returns the Gateway database of the test: the one its
// relay publishes from and its rail writes to.
func (e *env) gatewayDatabase() string {
	if e.gatewayDB == "" {
		e.gatewayDB = gatewaytest.New(e.t)
	}
	return e.gatewayDB
}

func (e *env) meta() *corev1.CommandMeta {
	e.keys++
	return &corev1.CommandMeta{IdempotencyKey: "key-" + strconv.Itoa(e.keys), CorrelationId: "corr", IssuedAt: timestamppb.New(e.clock.Now())}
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

// party owns the accounts of open.
const party = "party-1"

// open opens an active current account: the party is verified, the maker
// asks, the checker approves.
func (e *env) open() string {
	e.t.Helper()
	e.verify(party)
	return e.approve(e.requestOpen(party)).AccountId
}

// known makes a natural person known to Core, not verified yet, and
// returns its id.
func (e *env) known(partyID string) string {
	e.t.Helper()
	call(e.t, e.c.SetPartyStatus, &corev1.SetPartyStatusRequest{
		Meta: e.meta(), PartyId: partyID, Kind: corev1.PartyKind_PARTY_KIND_NATURAL, Status: corev1.PartyStatus_PARTY_STATUS_UNVERIFIED,
	})
	return partyID
}

func (e *env) verify(partyID string) *corev1.SetPartyStatusResponse {
	e.t.Helper()
	return call(e.t, e.c.SetPartyStatus, &corev1.SetPartyStatusRequest{
		Meta: e.meta(), PartyId: partyID, Kind: corev1.PartyKind_PARTY_KIND_NATURAL, Status: corev1.PartyStatus_PARTY_STATUS_VERIFIED,
	})
}

// requestOpen is the maker's half of an opening; it returns the approval.
func (e *env) requestOpen(partyID string) string {
	e.t.Helper()
	resp := call(e.t, e.c.OpenAccount, &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, EntityCode: coreapp.EntityMain, PartyId: partyID})
	if resp.RejectionReason != "" || resp.ApprovalId == "" {
		e.t.Fatalf("open account: %v", resp)
	}
	return resp.ApprovalId
}

// decide is the checker approving; the approved command may be refused.
func (e *env) decide(approvalID string) *corev1.ApproveResponse {
	e.t.Helper()
	return call(e.t, e.checker.Approve, &corev1.ApproveRequest{Meta: e.meta(), ApprovalId: approvalID})
}

// approve is decide for a command that must then be accepted.
func (e *env) approve(approvalID string) *corev1.ApproveResponse {
	e.t.Helper()
	resp := e.decide(approvalID)
	if approvalID == "" || resp.RejectionReason != "" || resp.AccountId == "" {
		e.t.Fatalf("approve %q: %v", approvalID, resp)
	}
	return resp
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
