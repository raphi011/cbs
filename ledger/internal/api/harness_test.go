package api_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"
	"pgregory.net/rapid"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/api/gen/cbs/ledger/v1/ledgerv1connect"
	"github.com/raphi011/cbs/ledger/internal/api"
	"github.com/raphi011/cbs/ledger/internal/chain"
	"github.com/raphi011/cbs/ledger/internal/monitor"
	"github.com/raphi011/cbs/ledger/internal/posting"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/ledger/ledgertest"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/idempotency"
	"github.com/raphi011/cbs/platform/money"
	"github.com/raphi011/cbs/platform/tenant"
)

var ctx = context.Background()

// The state machine needs longer runs than rapid's 30 steps to get from an
// empty ledger to captures, sweeps and reversals. A -rapid.steps flag wins.
func TestMain(m *testing.M) {
	_ = flag.Set("rapid.steps", "50")
	os.Exit(m.Run())
}

type client = ledgerv1connect.LedgerServiceClient

// env is the Ledger's handler on a test server over a database of its own.
// Everything runs as ledger_app.
type env struct {
	db     *ledgertest.DB
	router *tenant.Router
	url    string
}

func newEnv(t testing.TB) *env {
	t.Helper()
	db := ledgertest.New(t)
	router := &tenant.Router{Default: db.App}
	mux := http.NewServeMux()
	mux.Handle(api.NewHandler(router, db.Clock, testWindow, tenant.HeaderResolver{}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &env{db: db, router: router, url: srv.URL}
}

// client sends every request with the tenant's header.
func (e *env) client(tenantID id.ID) client {
	return ledgerv1connect.NewLedgerServiceClient(http.DefaultClient, e.url, connect.WithInterceptors(
		connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				req.Header().Set(tenant.Header, tenantID.String())
				return next(ctx, req)
			}
		})))
}

// inTx runs fn as ledger_app with the tenant set.
func (e *env) inTx(t rapid.TB, tenantID id.ID, fn func(tx pgx.Tx)) {
	t.Helper()
	err := e.router.InTx(tenant.With(ctx, tenantID), func(tx pgx.Tx) error {
		fn(tx)
		return nil
	})
	if err != nil {
		t.Fatalf("transaction as ledger_app: %v", err)
	}
}

func query[T any](t rapid.TB, tx pgx.Tx, sql string, args ...any) []T {
	t.Helper()
	rows, _ := tx.Query(ctx, sql, args...)
	out, err := pgx.CollectRows(rows, pgx.RowToStructByName[T])
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return out
}

func count(t rapid.TB, tx pgx.Tx, table string) (n int) {
	t.Helper()
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// call sends a request that must succeed.
func call[Req, Resp any](t rapid.TB, fn func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error), req *Req) *Resp {
	t.Helper()
	resp, err := fn(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("%T failed: %v", req, err)
	}
	return resp.Msg
}

// codeOf sends a request and returns its error code, 0 if it succeeded.
func codeOf[Req, Resp any](fn func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error), req *Req) connect.Code {
	if _, err := fn(ctx, connect.NewRequest(req)); err != nil {
		return connect.CodeOf(err)
	}
	return 0
}

func mustID(t rapid.TB, s string) id.ID {
	t.Helper()
	v, err := id.Parse(s)
	if err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return v
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// checkIntegrity recomputes every hash of the tenant from the stored rows and
// checks invariant 1: metadata and header hash of each transaction, the hash
// chain and gapless seq of each account, and last_seq and last_hash. It then
// runs the monitor's checks over every account, which must agree.
func checkIntegrity(t rapid.TB, tx pgx.Tx) {
	t.Helper()
	personal := map[id.ID][]store.TransactionPii{}
	for _, row := range query[store.TransactionPii](t, tx, "SELECT * FROM transaction_pii") {
		personal[row.TransactionID] = append(personal[row.TransactionID], row)
	}
	headers := map[id.ID]chain.Hash{}
	for _, txn := range query[store.Transaction](t, tx, "SELECT * FROM transactions") {
		var stored map[string]posting.StoredField
		var hexHashes map[string]string
		if err := json.Unmarshal(txn.Metadata, &stored); err != nil {
			t.Fatalf("metadata of %s: %v", txn.TransactionID, err)
		}
		if err := json.Unmarshal(txn.MetadataFieldHashes, &hexHashes); err != nil {
			t.Fatalf("metadata_field_hashes of %s: %v", txn.TransactionID, err)
		}
		hashes := map[string]chain.Hash{}
		for field, h := range hexHashes {
			b, err := hex.DecodeString(h)
			if err != nil || len(b) != len(chain.Hash{}) {
				t.Fatalf("transaction %s: field hash of %s is not 32 bytes of hex", txn.TransactionID, field)
			}
			hashes[field] = chain.Hash(b)
		}
		for field, f := range stored {
			var salt [chain.SaltSize]byte
			if _, err := hex.Decode(salt[:], []byte(f.Salt)); err != nil {
				t.Fatalf("salt of %s.%s: %v", txn.TransactionID, field, err)
			}
			if chain.FieldHash(salt, f.Value) != hashes[field] {
				t.Fatalf("transaction %s: field hash of %s does not match its value and salt", txn.TransactionID, field)
			}
		}
		for _, row := range personal[txn.TransactionID] {
			if len(row.Salt) != chain.SaltSize || chain.FieldHash([chain.SaltSize]byte(row.Salt), row.Value) != hashes[row.Field] {
				t.Fatalf("transaction %s: personal field %s does not match its field hash", txn.TransactionID, row.Field)
			}
			if _, both := stored[row.Field]; both {
				t.Fatalf("transaction %s: personal field %s is also stored in the clear", txn.TransactionID, row.Field)
			}
		}
		// A redacted personal field leaves a hash without a value.
		if len(stored)+len(personal[txn.TransactionID]) > len(hashes) {
			t.Fatalf("transaction %s: %d values, %d field hashes", txn.TransactionID, len(stored)+len(personal[txn.TransactionID]), len(hashes))
		}
		if chain.MetadataHash(hashes) != chain.Hash(txn.MetadataHash) {
			t.Fatalf("transaction %s: metadata hash mismatch", txn.TransactionID)
		}
		header := chain.HeaderHash(chain.Header{
			TransactionID: txn.TransactionID, IdempotencyKey: txn.IdempotencyKey, TypeCode: txn.TypeCode,
			ReversesTransactionID: txn.ReversesTransactionID, HoldID: txn.HoldID, Actor: txn.Actor,
			CorrelationID: deref(txn.CorrelationID), CausationID: deref(txn.CausationID), MetadataHash: chain.Hash(txn.MetadataHash),
		})
		if txn.HashVersion != chain.Version || header != chain.Hash(txn.HeaderHash) {
			t.Fatalf("transaction %s: header hash mismatch", txn.TransactionID)
		}
		headers[txn.TransactionID] = header
	}

	last := map[id.ID]store.Posting{}
	for _, p := range query[store.Posting](t, tx, "SELECT * FROM postings ORDER BY account_id, seq") {
		prev := chain.Hash{}
		if p.Seq != last[p.AccountID].Seq+1 {
			t.Fatalf("account %s: seq %d follows %d", p.AccountID, p.Seq, last[p.AccountID].Seq)
		}
		if p.Seq > 1 {
			prev = chain.Hash(last[p.AccountID].Hash)
		}
		header, ok := headers[p.TransactionID]
		if !ok {
			t.Fatalf("posting %s/%d: no transaction %s", p.AccountID, p.Seq, p.TransactionID)
		}
		want := chain.PostingHash(chain.Posting{
			Prev: prev, TenantID: p.TenantID, AccountID: p.AccountID, Seq: p.Seq, EntityID: p.EntityID, AssetID: p.AssetID,
			Direction: p.Direction, Amount: p.Amount, BookedAt: p.BookedAt.Time, BusinessDate: p.BusinessDate.Time,
			ValueDate: p.ValueDate.Time, HeaderHash: header,
		})
		if p.HashVersion != chain.Version || want != chain.Hash(p.Hash) {
			t.Fatalf("posting %s/%d: hash mismatch", p.AccountID, p.Seq)
		}
		last[p.AccountID] = p
	}
	// Holds: event_seq per hold is 1 to n starting with created; an open hold
	// carries the amount and seq of its last event; a hold without a row has
	// ended; pending_debit and reserved are the sums of the open holds.
	type held struct{ pendingDebit, reserved, pendingCredit money.Amount }
	sums := map[id.ID]held{}
	open := map[id.ID]store.OpenHold{}
	for _, h := range query[store.OpenHold](t, tx, "SELECT * FROM open_holds") {
		open[h.HoldID] = h
		sum := sums[h.AccountID]
		switch h.HoldKind {
		case "authorisation":
			sum.pendingDebit = sum.pendingDebit.Add(h.Amount)
		case "incoming":
			sum.pendingCredit = sum.pendingCredit.Add(h.Amount)
		default:
			sum.reserved = sum.reserved.Add(h.Amount)
		}
		sums[h.AccountID] = sum
	}
	lastEvent := map[id.ID]store.HoldEvent{}
	for _, ev := range query[store.HoldEvent](t, tx, "SELECT * FROM hold_events ORDER BY hold_id, event_seq") {
		if ev.EventSeq != lastEvent[ev.HoldID].EventSeq+1 || (ev.EventSeq == 1) != (ev.Event == "created") {
			t.Fatalf("hold %s: event %d (%s) follows %d", ev.HoldID, ev.EventSeq, ev.Event, lastEvent[ev.HoldID].EventSeq)
		}
		if prev := lastEvent[ev.HoldID].Event; prev == "released" || prev == "expired" {
			t.Fatalf("hold %s: event %s after %s", ev.HoldID, ev.Event, prev)
		}
		lastEvent[ev.HoldID] = ev
	}
	for holdID, ev := range lastEvent {
		h, isOpen := open[holdID]
		ended := ev.Event == "released" || ev.Event == "expired" || (ev.Event == "captured" && ev.AmountAfter.IsZero())
		switch {
		case isOpen && (h.LastEventSeq != ev.EventSeq || !h.Amount.Equal(ev.AmountAfter) || h.AccountID != ev.AccountID || h.HoldKind != ev.HoldKind):
			t.Fatalf("open hold %+v does not match its last event %+v", h, ev)
		case isOpen && (ev.Event == "released" || ev.Event == "expired"):
			t.Fatalf("hold %s is open after it %s", holdID, ev.Event)
		case !isOpen && !ended:
			t.Fatalf("hold %s has no open row, its last event is %s", holdID, ev.Event)
		}
		delete(open, holdID)
	}
	if len(open) > 0 {
		t.Fatalf("open holds without events: %v", open)
	}
	var accountIDs []id.ID
	for _, b := range query[store.Balance](t, tx, "SELECT * FROM balances") {
		accountIDs = append(accountIDs, b.AccountID)
		if sum := sums[b.AccountID]; !b.PendingDebit.Equal(sum.pendingDebit) || !b.Reserved.Equal(sum.reserved) || !b.PendingCredit.Equal(sum.pendingCredit) {
			t.Fatalf("account %s: pending_debit %s and reserved %s, open holds sum to %s and %s",
				b.AccountID, b.PendingDebit, b.Reserved, sum.pendingDebit, sum.reserved)
		}
		head := make([]byte, 32)
		if p, ok := last[b.AccountID]; ok {
			head = p.Hash
			if !p.BalanceAfter.Equal(b.Booked) {
				t.Fatalf("account %s: booked %s, last balance_after %s", b.AccountID, b.Booked, p.BalanceAfter)
			}
		}
		if b.LastSeq != last[b.AccountID].Seq || string(b.LastHash) != string(head) {
			t.Fatalf("account %s: last_seq or last_hash is not that of its last posting", b.AccountID)
		}
	}
	if err := monitor.Balanced(ctx, store.New(tx), time.Time{}); err != nil {
		t.Fatalf("%v", err)
	}
	if err := monitor.Accounts(ctx, store.New(tx), accountIDs); err != nil {
		t.Fatalf("%v", err)
	}
}

// fixture is a tenant with one calendar, entity and asset.
type fixture struct {
	*env
	t        testing.TB
	tenantID id.ID
	c        client
	calendar string
	entity   string
	asset    string
	keys     int
}

const businessDate = "2026-01-15"

func (e *env) seed(t testing.TB) *fixture {
	t.Helper()
	f := &fixture{env: e, t: t, tenantID: e.db.NewTenant(t)}
	f.c = e.client(f.tenantID)
	f.calendar = call(t, f.c.CreateCalendar, &ledgerv1.CreateCalendarRequest{
		Meta: f.meta(), CurrentBusinessDate: businessDate,
	}).CalendarId
	f.entity = f.newEntity("E1")
	f.asset = call(t, f.c.CreateAsset, &ledgerv1.CreateAssetRequest{
		Meta: f.meta(), Code: "EUR", Class: ledgerv1.AssetClass_ASSET_CLASS_FIAT, Scale: 2,
		CalendarId: f.calendar,
	}).AssetId
	return f
}

// meta returns a fresh idempotency key.
// testWindow is the idempotency window of the tests: a command may be a day
// old, and its key is kept a day longer.
var testWindow = idempotency.Default

func (f *fixture) meta() *ledgerv1.CommandMeta {
	f.keys++
	return &ledgerv1.CommandMeta{IdempotencyKey: fmt.Sprintf("key-%d", f.keys), Actor: "test", IssuedAt: timestamppb.New(f.db.Clock.Now())}
}

func (f *fixture) newEntity(code string) string {
	f.t.Helper()
	return call(f.t, f.c.CreateEntity, &ledgerv1.CreateEntityRequest{Meta: f.meta(), Code: code}).EntityId
}

func (f *fixture) account(checked bool) string {
	f.t.Helper()
	return f.accountOf(f.entity, checked)
}

// accountOf opens a credit-normal account.
func (f *fixture) accountOf(entity string, checked bool) string {
	f.t.Helper()
	return call(f.t, f.c.OpenAccount, &ledgerv1.OpenAccountRequest{
		Meta: f.meta(), EntityId: entity, AssetId: f.asset, Checked: checked, NormalSide: ledgerv1.Direction_DIRECTION_CREDIT,
	}).AccountId
}

// debitNormal opens a checked debit-normal account, as a loan's.
func (f *fixture) debitNormal() string {
	f.t.Helper()
	return call(f.t, f.c.OpenAccount, &ledgerv1.OpenAccountRequest{
		Meta: f.meta(), EntityId: f.entity, AssetId: f.asset, Checked: true, NormalSide: ledgerv1.Direction_DIRECTION_DEBIT,
	}).AccountId
}

func (f *fixture) debit(account, amount string) *ledgerv1.PostingInput {
	return &ledgerv1.PostingInput{
		AccountId: account, EntityId: f.entity, AssetId: f.asset, Direction: ledgerv1.Direction_DIRECTION_DEBIT, Amount: amount,
	}
}

func (f *fixture) credit(account, amount string) *ledgerv1.PostingInput {
	p := f.debit(account, amount)
	p.Direction = ledgerv1.Direction_DIRECTION_CREDIT
	return p
}

func (f *fixture) request(postings ...*ledgerv1.PostingInput) *ledgerv1.PostTransactionRequest {
	return &ledgerv1.PostTransactionRequest{Meta: f.meta(), TypeCode: "TRANSFER", Postings: postings}
}

func (f *fixture) post(postings ...*ledgerv1.PostingInput) *ledgerv1.PostTransactionResponse {
	f.t.Helper()
	return call(f.t, f.c.PostTransaction, f.request(postings...))
}

// constrain replaces the constraints of an account. The request starts
// without any; change sets what the test needs.
func (f *fixture) constrain(account string, change func(*ledgerv1.SetAccountConstraintsRequest)) *ledgerv1.SetAccountConstraintsResponse {
	f.t.Helper()
	req := &ledgerv1.SetAccountConstraintsRequest{Meta: f.meta(), AccountId: account}
	change(req)
	resp := call(f.t, f.c.SetAccountConstraints, req)
	if resp.RejectionReason != "" {
		f.t.Fatalf("SetAccountConstraints rejected: %s", resp.RejectionReason)
	}
	return resp
}

func (f *fixture) limit(account, limit string) {
	f.t.Helper()
	f.constrain(account, func(r *ledgerv1.SetAccountConstraintsRequest) { r.CreditLimit = limit })
}

// hold creates a hold that must be accepted and returns its id.
func (f *fixture) hold(account string, kind ledgerv1.HoldKind, amount string) string {
	f.t.Helper()
	resp := call(f.t, f.c.CreateHold, &ledgerv1.CreateHoldRequest{Meta: f.meta(), AccountId: account, Kind: kind, Amount: amount})
	if resp.RejectionReason != "" {
		f.t.Fatalf("CreateHold rejected: %s", resp.RejectionReason)
	}
	return resp.Hold.HoldId
}

// wantBalance asserts booked, pending_debit, reserved and available of an account.
func (f *fixture) wantBalance(account, booked, pendingDebit, reserved, available string) {
	f.t.Helper()
	b := call(f.t, f.c.GetBalances, &ledgerv1.GetBalancesRequest{AccountIds: []string{account}}).Balances[0]
	if got := [4]string{b.Booked, b.PendingDebit, b.Reserved, b.Available}; got != [4]string{booked, pendingDebit, reserved, available} {
		f.t.Errorf("balance of %s: booked, pending, reserved, available = %v, want %v", account, got, [4]string{booked, pendingDebit, reserved, available})
	}
}

// wantEvents asserts the complete event stream of a hold, each as
// "event amount_after".
func (f *fixture) wantEvents(hold string, want ...string) {
	f.t.Helper()
	f.inTx(f.t, f.tenantID, func(tx pgx.Tx) {
		var got []string
		for _, ev := range query[store.HoldEvent](f.t, tx, "SELECT * FROM hold_events WHERE hold_id = $1 ORDER BY event_seq", hold) {
			got = append(got, ev.Event+" "+ev.AmountAfter.String())
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			f.t.Errorf("events of hold %s:\n got %q\nwant %q", hold, got, want)
		}
	})
}

// line is the comparable form of a posting: seq, direction, amount, balance after.
func line(p *ledgerv1.Posting) string {
	direction := "C"
	if p.Direction == ledgerv1.Direction_DIRECTION_DEBIT {
		direction = "D"
	}
	return fmt.Sprintf("%d %s %s %s", p.Seq, direction, p.Amount, p.BalanceAfter)
}

// wantPostings asserts the complete posting set of an account, oldest first,
// each as "seq direction amount balance_after".
func (f *fixture) wantPostings(account string, want ...string) {
	f.t.Helper()
	postings := call(f.t, f.c.ListPostings, &ledgerv1.ListPostingsRequest{AccountId: account, PageSize: 1000}).Postings
	got := make([]string, len(postings))
	for i, p := range postings {
		got[len(postings)-1-i] = line(p)
		if p.AccountId != account || p.EntityId != f.entity || p.AssetId != f.asset {
			f.t.Errorf("posting %s/%d: account, entity or asset differ from the account's", account, p.Seq)
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		f.t.Errorf("postings of %s:\n got %q\nwant %q", account, got, want)
	}
}

// wantCounts asserts how many transactions and postings the tenant has, and
// that every stored hash and invariant 1 hold.
func (f *fixture) wantCounts(transactions, postings int) {
	f.t.Helper()
	f.inTx(f.t, f.tenantID, func(tx pgx.Tx) {
		if got := count(f.t, tx, "transactions"); got != transactions {
			f.t.Errorf("%d transactions, want %d", got, transactions)
		}
		if got := count(f.t, tx, "postings"); got != postings {
			f.t.Errorf("%d postings, want %d", got, postings)
		}
		checkIntegrity(f.t, tx)
	})
}
