package simrail

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	"github.com/raphi011/cbs/gateway/gatewaytest"
	"github.com/raphi011/cbs/gateway/internal/adapters/simrail/store"
	"github.com/raphi011/cbs/gateway/internal/identcache"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
	"github.com/raphi011/cbs/platform/tenant"
	"github.com/raphi011/cbs/platform/testdb"
)

// core is a Core that books every command and can lose its answer.
type core struct {
	corev1connect.CoreServiceClient
	resolve func() (*corev1.ResolveIdentifierResponse, error)
	lose    bool     // the next booking is made, and its answer lost
	calls   []string // the bookings: idempotency key and account
	divert  string   // set: Core's hook vetoes a credit and diverts it to this item
	ended   string   // the idempotency key of the capture or release that ended the hold
}

var errLost = errors.New("the answer was lost")

func (c *core) booked(key, account string) error {
	c.calls = append(c.calls, key+" "+account)
	if c.lose {
		c.lose = false
		return errLost
	}
	return nil
}

func (c *core) ListEntities(context.Context, *connect.Request[corev1.ListEntitiesRequest]) (*connect.Response[corev1.ListEntitiesResponse], error) {
	return connect.NewResponse(&corev1.ListEntitiesResponse{Entities: []*corev1.Entity{{Code: "MAIN", EntityId: "entity-main"}}}), nil
}

func (c *core) ResolveIdentifier(context.Context, *connect.Request[corev1.ResolveIdentifierRequest]) (*connect.Response[corev1.ResolveIdentifierResponse], error) {
	m, err := c.resolve()
	return connect.NewResponse(m), err
}

func (c *core) PostTransaction(_ context.Context, r *connect.Request[corev1.PostTransactionRequest]) (*connect.Response[corev1.PostTransactionResponse], error) {
	resp := &corev1.PostTransactionResponse{}
	if c.divert != "" {
		resp.RejectionReason, resp.SuspenseItemId = "screening_diverted", c.divert
	}
	return connect.NewResponse(resp), c.booked(r.Msg.Meta.IdempotencyKey, r.Msg.AccountId)
}

func (c *core) OpenSuspenseItem(_ context.Context, r *connect.Request[corev1.OpenSuspenseItemRequest]) (*connect.Response[corev1.OpenSuspenseItemResponse], error) {
	return connect.NewResponse(&corev1.OpenSuspenseItemResponse{ItemId: id.New(clock.System{}).String()}), c.booked(r.Msg.Meta.IdempotencyKey, "suspense")
}

func (c *core) CreateHold(_ context.Context, r *connect.Request[corev1.CreateHoldRequest]) (*connect.Response[corev1.CreateHoldResponse], error) {
	return connect.NewResponse(&corev1.CreateHoldResponse{HoldId: id.New(clock.System{}).String()}), c.booked(r.Msg.Meta.IdempotencyKey, r.Msg.AccountId)
}

// A hold ends once at Core: the first capture or release takes it, and the
// other is refused.
func (c *core) end(key, what string) (string, error) {
	if err := c.booked(key, what); err != nil {
		return "", err
	}
	if c.ended != "" && c.ended != key {
		return "hold_not_found", nil
	}
	c.ended = key
	return "", nil
}

func (c *core) CaptureHold(_ context.Context, r *connect.Request[corev1.CaptureHoldRequest]) (*connect.Response[corev1.CaptureHoldResponse], error) {
	reason, err := c.end(r.Msg.Meta.IdempotencyKey, "to "+r.Msg.Details.GetCounterpartyName())
	return connect.NewResponse(&corev1.CaptureHoldResponse{RejectionReason: reason}), err
}

func (c *core) ReleaseHold(_ context.Context, r *connect.Request[corev1.ReleaseHoldRequest]) (*connect.Response[corev1.ReleaseHoldResponse], error) {
	reason, err := c.end(r.Msg.Meta.IdempotencyKey, "")
	return connect.NewResponse(&corev1.ReleaseHoldResponse{RejectionReason: reason}), err
}

// The scheme's accept and its return of one payment are worked at once:
// both steps read the payment held. One of them takes it, and the other
// asks Core nothing until it has read the payment again. A step
// whose answer was lost repeats its call, with the payment's details.
func TestAnswersWorkedAtOnce(t *testing.T) {
	c := clock.NewTest(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	tenantID, account := id.New(c), id.New(c)
	ctx := tenant.With(context.Background(), tenantID)
	type step = func(*service, context.Context, store.SimrailPayment) error
	for _, tc := range []struct {
		name          string
		first, second step
		lose          bool   // the first step's answer from Core
		between       string // the status after the first step took the payment and lost its answer
		end           string
		want          []string
	}{
		{"the return first", (*service).undo, (*service).accept, false, "", "released", []string{"simrail:release:p "}},
		{"the accept first", (*service).accept, (*service).undo, false, "", "returned",
			[]string{"simrail:capture:p to Bob", "simrail:return:p " + account.String()}},
		{"the return first, its answer lost", (*service).undo, (*service).accept, true, "releasing", "released",
			[]string{"simrail:release:p ", "simrail:release:p "}},
		{"the accept first, its answer lost", (*service).accept, (*service).undo, true, "capturing", "returned",
			[]string{"simrail:capture:p to Bob", "simrail:capture:p to Bob", "simrail:return:p " + account.String()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &core{resolve: func() (*corev1.ResolveIdentifierResponse, error) {
				return &corev1.ResolveIdentifierResponse{
					Identifier: &corev1.Identifier{AccountId: account.String()}, AccountStatus: "active", AssetCode: "EUR", EntityCode: "MAIN",
				}, nil
			}}
			s := &service{
				cfg:    Config{Core: fake, Asset: "EUR", Entity: "MAIN", Clock: c},
				router: &tenant.Router{Default: testdb.Pool(t, gatewaytest.DSN(gatewaytest.New(t), "gateway_app"))},
				cache:  identcache.New(c, 0),
			}
			read := func() (p store.SimrailPayment) {
				t.Helper()
				p, err := s.payment(ctx, tenantID, "p")
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			amount, _ := money.Parse("10")
			typ, identifier, name, none := "legacy", "L-1", "Bob", ""
			err := s.router.InTx(ctx, func(tx pgx.Tx) error {
				_, err := store.New(tx).InsertPayment(ctx, store.InsertPaymentParams{
					TenantID: tenantID, Ref: "p", Direction: out, Status: "requested", Amount: amount,
					IdentifierType: &typ, Identifier: &identifier, CounterpartyName: &name, ReferenceText: &none,
				})
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.hold(ctx, read()); err != nil {
				t.Fatal(err)
			}
			fake.calls = nil
			held := read() // what both steps read
			if fake.lose = tc.lose; tc.lose {
				if err := tc.first(s, ctx, held); !errors.Is(err, errLost) {
					t.Fatalf("the first step, its answer lost: %v", err)
				}
				if p := read(); p.Status != tc.between {
					t.Fatalf("the payment is %s after the lost answer, want %s", p.Status, tc.between)
				}
				// The other step meanwhile, from what it read and from what is there now.
				if err := tc.second(s, ctx, held); !errors.Is(err, errMoved) {
					t.Fatalf("the second step on the payment it read held: %v", err)
				}
				if err := tc.second(s, ctx, read()); tc.between == "capturing" && !errors.Is(err, errWait) || tc.between == "releasing" && err != nil {
					t.Fatalf("the second step while the payment is %s: %v", tc.between, err)
				}
				if err := tc.first(s, ctx, read()); err != nil {
					t.Fatalf("the first step again: %v", err)
				}
			} else {
				if err := tc.first(s, ctx, held); err != nil {
					t.Fatal(err)
				}
				if err := tc.second(s, ctx, held); !errors.Is(err, errMoved) {
					t.Fatalf("the second step on the payment it read held: %v", err)
				}
			}
			// River works the second step again.
			if err := tc.second(s, ctx, read()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(fake.calls, tc.want) {
				t.Errorf("Core was asked %q, want %q", fake.calls, tc.want)
			}
			if p := read(); p.Status != tc.end || p.Reason != "" || p.CounterpartyName != nil {
				t.Errorf("the payment is %s (%s) with the name %v, want %s without", p.Status, p.Reason, p.CounterpartyName, tc.end)
			}
		})
	}
}

// A step whose answer from Core was lost is done again. Meanwhile the
// identifier names something else: the retry repeats the call it decided on
// and books nowhere else.
func TestRetryRepeatsTheDecision(t *testing.T) {
	ctx := context.Background()
	c := clock.NewTest(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	tenantID, first, second := id.New(c), id.New(c), id.New(c)
	ctx = tenant.With(ctx, tenantID)
	names := func(account id.ID, status string) func() (*corev1.ResolveIdentifierResponse, error) {
		return func() (*corev1.ResolveIdentifierResponse, error) {
			return &corev1.ResolveIdentifierResponse{
				Identifier: &corev1.Identifier{AccountId: account.String()}, AccountStatus: status, AssetCode: "EUR", EntityCode: "MAIN",
			}, nil
		}
	}
	for _, tc := range []struct {
		name, direction, status, end string
		step                         func(*service, context.Context, store.SimrailPayment) error
		after                        func() (*corev1.ResolveIdentifierResponse, error)
		want                         []string
	}{
		{"in, then the account closes", in, "received", "posted", (*service).in, names(first, "closing"),
			[]string{"simrail:credit:" + first.String() + ":p " + first.String(), "simrail:credit:" + first.String() + ":p " + first.String()}},
		{"in, then the identifier moves", in, "received", "posted", (*service).in, names(second, "active"),
			[]string{"simrail:credit:" + first.String() + ":p " + first.String(), "simrail:credit:" + first.String() + ":p " + first.String()}},
		// Vetoed and diverted by Core: in suspense, with Core's item.
		{"in, diverted to screening suspense", in, "received", "suspense", (*service).in, names(first, "active"),
			[]string{"simrail:credit:" + first.String() + ":p " + first.String(), "simrail:credit:" + first.String() + ":p " + first.String()}},
		{"in to suspense, then the identifier is assigned", in, "received", "suspense", (*service).in, names(second, "active"),
			[]string{"simrail:suspense:p suspense", "simrail:suspense:p suspense"}},
		{"out, then the account closes", out, "requested", "held", (*service).hold, names(first, "closing"),
			[]string{"simrail:hold:p " + first.String(), "simrail:hold:p " + first.String()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &core{resolve: names(first, "active"), lose: true}
			if strings.Contains(tc.name, "diverted") {
				fake.divert = second.String()
			}
			if tc.end == "suspense" && fake.divert == "" {
				fake.resolve = func() (*corev1.ResolveIdentifierResponse, error) {
					return nil, connect.NewError(connect.CodeNotFound, errors.New("no such identifier"))
				}
			}
			s := &service{
				cfg:    Config{Core: fake, Asset: "EUR", Entity: "MAIN", Clock: c},
				router: &tenant.Router{Default: testdb.Pool(t, gatewaytest.DSN(gatewaytest.New(t), "gateway_app"))},
				cache:  identcache.New(c, 0),
			}
			amount, _ := money.Parse("10")
			typ, identifier, none := "legacy", "L-1", ""
			read := func() (p store.SimrailPayment) {
				t.Helper()
				err := s.router.InTx(ctx, func(tx pgx.Tx) (err error) {
					p, err = store.New(tx).GetPayment(ctx, store.GetPaymentParams{TenantID: tenantID, Ref: "p"})
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			err := s.router.InTx(ctx, func(tx pgx.Tx) error {
				_, err := store.New(tx).InsertPayment(ctx, store.InsertPaymentParams{
					TenantID: tenantID, Ref: "p", Direction: tc.direction, Status: tc.status, Amount: amount,
					IdentifierType: &typ, Identifier: &identifier, CounterpartyName: &none, ReferenceText: &none,
				})
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.step(s, ctx, read()); !errors.Is(err, errLost) {
				t.Fatalf("the step whose answer is lost: %v", err)
			}
			fake.resolve = tc.after
			s.cache = identcache.New(c, 0) // the process started again
			if err := tc.step(s, ctx, read()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(fake.calls, tc.want) {
				t.Errorf("booked %q, want %q", fake.calls, tc.want)
			}
			p := read()
			if p.Status != tc.end {
				t.Errorf("the payment is %s, want %s", p.Status, tc.end)
			}
			if fake.divert != "" && (p.SuspenseItemID == nil || p.SuspenseItemID.String() != fake.divert) {
				t.Errorf("the diverted payment's item is %v, want %s", p.SuspenseItemID, fake.divert)
			}
		})
	}
}
