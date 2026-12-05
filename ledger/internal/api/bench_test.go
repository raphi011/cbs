package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/ledger/internal/api"
	"github.com/raphi011/cbs/ledger/ledgertest"
	"github.com/raphi011/cbs/platform/tenant"
)

const benchWriters = 16

// A benchmark runs several times on one database; keys never repeat.
var benchKey atomic.Int64

// benchFixture is the handler over HTTP as in the tests, with a pool wide
// enough that the writers contend in the database and not for connections.
func benchFixture(b *testing.B) *fixture {
	b.Helper()
	db := ledgertest.New(b)
	pool, err := pgxpool.New(ctx, ledgertest.DSN(db.Name, "ledger_app")+fmt.Sprintf("&pool_max_conns=%d", 2*benchWriters))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(pool.Close)
	router := &tenant.Router{Default: pool}
	mux := http.NewServeMux()
	mux.Handle(api.NewHandler(router, db.Clock, testWindow, tenant.HeaderResolver{}))
	srv := httptest.NewServer(mux)
	b.Cleanup(srv.Close)
	// The default keeps 2 idle connections per host; the writers would
	// spend their time dialling.
	http.DefaultTransport.(*http.Transport).MaxIdleConnsPerHost = 2 * benchWriters
	return (&env{db: db, router: router, url: srv.URL}).seed(b)
}

// transfers books b.N two-posting transactions from `writers` goroutines.
// Writer w moves 1 from debit[w] to credit[w] in asset[w].
func transfers(b *testing.B, f *fixture, writers int, debit, credit, asset []string) {
	b.Helper()
	var next atomic.Int64
	var wg sync.WaitGroup
	b.ResetTimer()
	for w := range writers {
		wg.Go(func() {
			for next.Add(1) <= int64(b.N) {
				posting := func(account string, direction ledgerv1.Direction) *ledgerv1.PostingInput {
					return &ledgerv1.PostingInput{AccountId: account, EntityId: f.entity, AssetId: asset[w], Direction: direction, Amount: "1"}
				}
				resp, err := f.c.PostTransaction(context.Background(), connect.NewRequest(&ledgerv1.PostTransactionRequest{
					Meta:     &ledgerv1.CommandMeta{IdempotencyKey: fmt.Sprintf("bench-%d", benchKey.Add(1)), Actor: "bench", IssuedAt: timestamppb.Now()},
					TypeCode: "TRANSFER",
					Postings: []*ledgerv1.PostingInput{
						posting(debit[w], ledgerv1.Direction_DIRECTION_DEBIT), posting(credit[w], ledgerv1.Direction_DIRECTION_CREDIT),
					},
				}))
				if err != nil || resp.Msg.RejectionReason != "" {
					b.Errorf("posting failed: %v %v", err, resp)
					return
				}
			}
		})
	}
	wg.Wait()
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "tx/s")
}

// B1. Recorded in docs/dev.md, not gated. Run with `make bench`.
//
//   - one-writer: the baseline, one transaction after another.
//   - own-accounts: 16 writers that share nothing but the calendar, whose
//     advisory lock they all hold shared.
//   - own-calendars: the same with a calendar and asset per writer. The
//     difference to own-accounts is the cost of the shared calendar lock.
//   - one-internal-account: 16 writers that all debit one unchecked account,
//     so they queue for its balance row.
func BenchmarkPostTransaction(b *testing.B) {
	f := benchFixture(b)
	repeat := func(s string) []string {
		out := make([]string, benchWriters)
		for i := range out {
			out[i] = s
		}
		return out
	}
	accounts := func(asset []string, checked bool) []string {
		out := make([]string, len(asset))
		for i := range out {
			out[i] = call(b, f.c.OpenAccount, &ledgerv1.OpenAccountRequest{Meta: f.meta(), EntityId: f.entity, AssetId: asset[i], Checked: checked, NormalSide: ledgerv1.Direction_DIRECTION_CREDIT}).AccountId
		}
		return out
	}
	oneAsset := repeat(f.asset)
	ownAssets := make([]string, benchWriters)
	for i := range ownAssets {
		calendar := call(b, f.c.CreateCalendar, &ledgerv1.CreateCalendarRequest{Meta: f.meta(), CurrentBusinessDate: businessDate}).CalendarId
		ownAssets[i] = call(b, f.c.CreateAsset, &ledgerv1.CreateAssetRequest{
			Meta: f.meta(), Code: fmt.Sprintf("A%d", i), Class: ledgerv1.AssetClass_ASSET_CLASS_FIAT, Scale: 2,
			CalendarId: calendar,
		}).AssetId
	}
	internal := f.account(false)

	b.Run("one-writer", func(b *testing.B) {
		transfers(b, f, 1, []string{internal}, accounts(oneAsset[:1], true), oneAsset)
	})
	b.Run("own-accounts", func(b *testing.B) {
		transfers(b, f, benchWriters, accounts(oneAsset, false), accounts(oneAsset, true), oneAsset)
	})
	b.Run("own-calendars", func(b *testing.B) {
		transfers(b, f, benchWriters, accounts(ownAssets, false), accounts(ownAssets, true), ownAssets)
	})
	b.Run("one-internal-account", func(b *testing.B) {
		transfers(b, f, benchWriters, repeat(internal), accounts(oneAsset, true), oneAsset)
	})
}
