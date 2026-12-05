package api_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/api/gen/cbs/ledger/v1/ledgerv1connect"
	"github.com/raphi011/cbs/ledger/db"
	"github.com/raphi011/cbs/ledger/internal/api"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/ledger/ledgertest"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
)

func TestPostTransaction(t *testing.T) {
	f := newEnv(t).seed(t)
	call(t, f.c.DefineMetadataField, &ledgerv1.DefineMetadataFieldRequest{
		Meta: f.meta(), Field: "purpose", Type: ledgerv1.MetadataType_METADATA_TYPE_STRING,
		Classification: ledgerv1.Classification_CLASSIFICATION_NON_PERSONAL,
	})
	world, a, b := f.account(false), f.account(true), f.account(true)

	fund := f.request(f.debit(world, "1000"), f.credit(a, "1000"))
	fund.Meta.CorrelationId, fund.Meta.CausationId = "corr-1", "cause-1"
	fund.Metadata = map[string]string{"purpose": "salary"}
	funded := call(t, f.c.PostTransaction, fund)

	transfer := f.debit(a, "300")
	transfer.ValueDate = "2026-01-20"
	moved := f.post(transfer, f.credit(b, "300"))

	// The response: postings in request order, balances by account.
	if funded.RejectionReason != "" || len(funded.Postings) != 2 || len(funded.Balances) != 2 {
		t.Fatalf("funding response: %v", funded)
	}
	if got := []string{line(funded.Postings[0]), line(funded.Postings[1])}; got[0] != "1 D 1000 -1000" || got[1] != "1 C 1000 1000" {
		t.Errorf("funding postings: %q", got)
	}
	if p := moved.Postings[0]; p.AccountId != a || p.TransactionId != moved.TransactionId ||
		p.BusinessDate != businessDate || p.ValueDate != "2026-01-20" || !p.BookedAt.AsTime().Equal(f.db.Clock.Now()) {
		t.Errorf("debit posting: %v", p)
	}
	if p := moved.Postings[1]; p.ValueDate != businessDate {
		t.Errorf("value date defaults to the business date, got %s", p.ValueDate)
	}

	f.wantPostings(world, "1 D 1000 -1000")
	f.wantPostings(a, "1 C 1000 1000", "2 D 300 700")
	f.wantPostings(b, "1 C 300 300")
	f.wantCounts(2, 4)

	balances := call(t, f.c.GetBalances, &ledgerv1.GetBalancesRequest{AccountIds: []string{a, b, world}}).Balances
	want := map[string]*ledgerv1.Balance{
		world: {AccountId: world, Booked: "-1000", PendingDebit: "0", Reserved: "0", CreditLimit: "0", Available: "-1000", LastSeq: 1, PendingCredit: "0"},
		a:     {AccountId: a, Booked: "700", PendingDebit: "0", Reserved: "0", CreditLimit: "0", Available: "700", LastSeq: 2, PendingCredit: "0"},
		b:     {AccountId: b, Booked: "300", PendingDebit: "0", Reserved: "0", CreditLimit: "0", Available: "300", LastSeq: 1, PendingCredit: "0"},
	}
	if len(balances) != 3 {
		t.Fatalf("got %d balances", len(balances))
	}
	for i, got := range balances {
		if !proto.Equal(got, want[got.AccountId]) {
			t.Errorf("balance: got %v, want %v", got, want[got.AccountId])
		}
		if i > 0 && balances[i-1].AccountId >= got.AccountId {
			t.Error("balances are not ordered by account id")
		}
	}
	for _, got := range moved.Balances {
		if !proto.Equal(got, want[got.AccountId]) {
			t.Errorf("balance in the response: got %v, want %v", got, want[got.AccountId])
		}
	}

	txn := call(t, f.c.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: funded.TransactionId})
	if txn.TransactionId != funded.TransactionId || txn.IdempotencyKey != fund.Meta.IdempotencyKey || txn.TypeCode != "TRANSFER" ||
		txn.Actor != "test" || txn.CorrelationId != "corr-1" || txn.CausationId != "cause-1" || txn.HashVersion != 1 ||
		txn.Metadata["purpose"] != "salary" || len(txn.Metadata) != 1 || len(txn.Postings) != 2 {
		t.Errorf("GetTransaction: %v", txn)
	}
	for _, p := range txn.Postings {
		if p.TransactionId != funded.TransactionId || p.Amount != "1000" {
			t.Errorf("posting of the transaction: %v", p)
		}
	}

	cmd := call(t, f.c.GetCommand, &ledgerv1.GetCommandRequest{IdempotencyKey: fund.Meta.IdempotencyKey})
	stored := &ledgerv1.PostTransactionResponse{}
	if err := proto.Unmarshal(cmd.Response, stored); err != nil {
		t.Fatal(err)
	}
	if cmd.CommandType != "PostTransaction" || cmd.Outcome != ledgerv1.CommandOutcome_COMMAND_OUTCOME_ACCEPTED ||
		cmd.TransactionId != funded.TransactionId || cmd.RejectionReason != "" || cmd.Actor != "test" ||
		!cmd.ReceivedAt.AsTime().Equal(f.db.Clock.Now()) || !proto.Equal(stored, funded) {
		t.Errorf("GetCommand: %v", cmd)
	}
}

func TestRejections(t *testing.T) {
	f := newEnv(t).seed(t)
	world, funded := f.account(false), f.account(true)
	f.post(f.debit(world, "100"), f.credit(funded, "100"))

	other := f.newEntity("E2")
	otherEntity := func(p *ledgerv1.PostingInput) *ledgerv1.PostingInput {
		p.EntityId = other
		return p
	}
	withFloor := func(p *ledgerv1.PostingInput, floor string) *ledgerv1.PostingInput {
		p.MinAvailable = floor
		return p
	}
	set := func(change func(*ledgerv1.SetAccountConstraintsRequest)) string {
		account := f.account(false)
		f.constrain(account, change)
		return account
	}
	allowFee := func(r *ledgerv1.SetAccountConstraintsRequest) {
		r.TypeCodeAllowlist = &ledgerv1.TypeCodeAllowlist{TypeCodes: []string{"FEE"}}
	}
	closed := f.account(false)
	if resp := call(t, f.c.CloseAccount, &ledgerv1.CloseAccountRequest{Meta: f.meta(), AccountId: closed}); resp.RejectionReason != "" {
		t.Fatalf("CloseAccount: %v", resp)
	}
	// Overdrawn by 80 within a limit that is then withdrawn.
	overdrawn := f.account(true)
	f.limit(overdrawn, "100")
	f.post(f.debit(overdrawn, "80"), f.credit(world, "80"))
	f.limit(overdrawn, "0")
	f.wantPostings(world, "1 D 100 -100", "2 C 80 -20")
	f.wantPostings(overdrawn, "1 D 80 -80")

	for _, c := range []struct {
		name     string
		typeCode string
		postings []*ledgerv1.PostingInput
		want     string
	}{
		{"debits exceed credits", "", []*ledgerv1.PostingInput{f.debit(world, "5"), f.credit(funded, "4")}, "unbalanced"},
		{"one-sided", "", []*ledgerv1.PostingInput{f.credit(funded, "5")}, "unbalanced"},
		{
			"balanced per asset, not per entity", "",
			[]*ledgerv1.PostingInput{f.debit(world, "5"), otherEntity(f.credit(f.accountOf(other, false), "5"))},
			"unbalanced",
		},
		{"entity is not the account's", "", []*ledgerv1.PostingInput{otherEntity(f.debit(world, "5")), otherEntity(f.credit(funded, "5"))}, "entity_mismatch"},
		{
			"asset is not the account's", "",
			[]*ledgerv1.PostingInput{{
				AccountId: world, EntityId: f.entity, AssetId: f.entity, Direction: ledgerv1.Direction_DIRECTION_DEBIT, Amount: "5",
			}, f.credit(funded, "5")},
			"asset_mismatch",
		},
		{"unknown account", "", []*ledgerv1.PostingInput{f.debit(world, "5"), f.credit(f.entity, "5")}, "account_not_found"},
		{
			"closed account", "",
			[]*ledgerv1.PostingInput{f.debit(world, "5"), f.credit(closed, "5")},
			"account_closed",
		},
		{
			"debits blocked", "",
			[]*ledgerv1.PostingInput{f.debit(set(func(r *ledgerv1.SetAccountConstraintsRequest) { r.BlockDebits = true }), "5"), f.credit(world, "5")},
			"debits_blocked",
		},
		{
			"credits blocked", "",
			[]*ledgerv1.PostingInput{f.debit(world, "5"), f.credit(set(func(r *ledgerv1.SetAccountConstraintsRequest) { r.BlockCredits = true }), "5")},
			"credits_blocked",
		},
		{
			"type code not on the allow-list", "",
			[]*ledgerv1.PostingInput{f.debit(world, "5"), f.credit(set(allowFee), "5")},
			"type_code_not_allowed",
		},
		{
			"type code on the allow-list", "FEE",
			[]*ledgerv1.PostingInput{f.debit(world, "5"), f.credit(set(allowFee), "5")},
			"",
		},
		{"more than the balance", "", []*ledgerv1.PostingInput{f.debit(funded, "101"), f.credit(world, "101")}, "insufficient_funds"},
		{
			"two debits that together exceed the balance", "",
			[]*ledgerv1.PostingInput{f.debit(funded, "60"), f.debit(funded, "60"), f.credit(world, "120")},
			"insufficient_funds",
		},
		{"below the floor", "", []*ledgerv1.PostingInput{withFloor(f.debit(funded, "60"), "50"), f.credit(world, "60")}, "insufficient_funds"},
		{"debit on an overdrawn account", "", []*ledgerv1.PostingInput{f.debit(overdrawn, "1"), f.credit(world, "1")}, "insufficient_funds"},
		{"net credit on an overdrawn account", "", []*ledgerv1.PostingInput{f.debit(overdrawn, "1"), f.credit(overdrawn, "10"), f.debit(world, "9")}, ""},
		{"down to the floor", "", []*ledgerv1.PostingInput{withFloor(f.debit(funded, "50"), "50"), f.credit(world, "50")}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := f.request(c.postings...)
			if c.typeCode != "" {
				req.TypeCode = c.typeCode
			}
			var before, after [3]int
			counts := func(into *[3]int) {
				f.inTx(t, f.tenantID, func(tx pgx.Tx) {
					*into = [3]int{count(t, tx, "transactions"), count(t, tx, "postings"), count(t, tx, "commands")}
				})
			}
			counts(&before)
			resp := call(t, f.c.PostTransaction, req)
			counts(&after)
			if resp.RejectionReason != c.want {
				t.Fatalf("rejection reason %q, want %q", resp.RejectionReason, c.want)
			}
			cmd := call(t, f.c.GetCommand, &ledgerv1.GetCommandRequest{IdempotencyKey: req.Meta.IdempotencyKey})
			if c.want == "" {
				if after != [3]int{before[0] + 1, before[1] + len(c.postings), before[2] + 1} || cmd.TransactionId != resp.TransactionId {
					t.Errorf("accepted: rows went from %v to %v", before, after)
				}
				return
			}
			// A rejection books nothing and is recorded under its key.
			if after != [3]int{before[0], before[1], before[2] + 1} {
				t.Errorf("rejected: rows went from %v to %v", before, after)
			}
			if resp.TransactionId != "" || len(resp.Postings) != 0 || len(resp.Balances) != 0 {
				t.Errorf("rejected response carries a transaction: %v", resp)
			}
			if cmd.Outcome != ledgerv1.CommandOutcome_COMMAND_OUTCOME_REJECTED || cmd.RejectionReason != c.want || cmd.TransactionId != "" {
				t.Errorf("GetCommand: %v", cmd)
			}
			if again := call(t, f.c.PostTransaction, req); !proto.Equal(again, resp) {
				t.Errorf("replay of a rejection: got %v, want %v", again, resp)
			}
		})
	}

	// Only the accepted cases moved money.
	f.wantPostings(funded, "1 C 100 100", "2 D 50 50")
	f.wantPostings(overdrawn, "1 D 80 -80", "2 D 1 -81", "3 C 10 -71")
	f.wantPostings(world, "1 D 100 -100", "2 C 80 -20", "3 D 5 -25", "4 D 9 -34", "5 C 50 16")
	f.wantCounts(5, 11)
}

// P4, invariant 3.
func TestIdempotency(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(true)

	req := f.request(f.debit(world, "100"), f.credit(a, "100"))
	first := call(t, f.c.PostTransaction, req)
	f.db.Clock.Advance(time.Hour)
	replayMeta := proto.Clone(req).(*ledgerv1.PostTransactionRequest)
	replayMeta.Meta.CorrelationId = "another trace" // meta is not part of the payload
	for _, again := range []*ledgerv1.PostTransactionRequest{req, replayMeta} {
		if got := call(t, f.c.PostTransaction, again); !proto.Equal(got, first) {
			t.Errorf("replay: got %v, want %v", got, first)
		}
	}
	f.wantPostings(world, "1 D 100 -100")
	f.wantPostings(a, "1 C 100 100")
	f.wantCounts(1, 2)

	other := proto.Clone(req).(*ledgerv1.PostTransactionRequest)
	other.Postings[0].Amount, other.Postings[1].Amount = "101", "101"
	if code := codeOf(f.c.PostTransaction, other); code != connect.CodeAlreadyExists {
		t.Errorf("same key, another payload: code %v, want already_exists", code)
	}
	if code := codeOf(f.c.CreateEntity, &ledgerv1.CreateEntityRequest{Meta: req.Meta, Code: "E9"}); code != connect.CodeAlreadyExists {
		t.Errorf("same key, another command: code %v, want already_exists", code)
	}

	// A registry command replays as well.
	entity := &ledgerv1.CreateEntityRequest{Meta: f.meta(), Code: "E2"}
	if id1, id2 := call(t, f.c.CreateEntity, entity).EntityId, call(t, f.c.CreateEntity, entity).EntityId; id1 != id2 {
		t.Errorf("replayed CreateEntity returned %s, then %s", id1, id2)
	}

	// 50 concurrent sends of one key produce one transaction and one response.
	const sends = 50
	racing := f.request(f.debit(a, "1"), f.credit(world, "1"))
	responses := make([]*ledgerv1.PostTransactionResponse, sends)
	errs := make([]error, sends)
	var wg sync.WaitGroup
	for i := range sends {
		wg.Go(func() {
			resp, err := f.c.PostTransaction(ctx, connect.NewRequest(racing))
			if err == nil {
				responses[i] = resp.Msg
			}
			errs[i] = err
		})
	}
	wg.Wait()
	for i := range sends {
		if errs[i] != nil {
			t.Fatalf("send %d: %v", i, errs[i])
		}
		if !proto.Equal(responses[i], responses[0]) {
			t.Fatalf("send %d got another response: %v, want %v", i, responses[i], responses[0])
		}
	}
	f.wantPostings(world, "1 D 100 -100", "2 C 1 -99")
	f.wantPostings(a, "1 C 100 100", "2 D 1 99")
	f.wantCounts(2, 4)
}

// P5, invariant 4: K clients racing to spend one checked balance succeed
// exactly as often as the balance allows.
func TestConcurrentSpend(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(true)
	f.post(f.debit(world, "10"), f.credit(a, "10"))

	const clients = 30
	requests := make([]*ledgerv1.PostTransactionRequest, clients)
	for i := range requests {
		requests[i] = f.request(f.debit(a, "1"), f.credit(world, "1"))
	}
	reasons := make([]string, clients)
	var wg sync.WaitGroup
	for i, req := range requests {
		wg.Go(func() {
			resp, err := f.c.PostTransaction(ctx, connect.NewRequest(req))
			if err != nil {
				reasons[i] = err.Error()
				return
			}
			reasons[i] = resp.Msg.RejectionReason
		})
	}
	wg.Wait()
	tally := map[string]int{}
	for _, reason := range reasons {
		tally[reason]++
	}
	if len(tally) != 2 || tally[""] != 10 || tally["insufficient_funds"] != clients-10 {
		t.Fatalf("outcomes %v, want 10 accepted and %d insufficient_funds", tally, clients-10)
	}

	wantA, wantWorld := []string{"1 C 10 10"}, []string{"1 D 10 -10"}
	for i := 1; i <= 10; i++ {
		wantA = append(wantA, fmt.Sprintf("%d D 1 %d", i+1, 10-i))
		wantWorld = append(wantWorld, fmt.Sprintf("%d C 1 %d", i+1, i-10))
	}
	f.wantPostings(a, wantA...)
	f.wantPostings(world, wantWorld...)
	f.wantCounts(11, 22)
}

func TestListPostingsPages(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(false)
	for range 4 {
		f.post(f.debit(world, "1"), f.credit(a, "1"))
	}
	f.defineField("purpose", ledgerv1.Classification_CLASSIFICATION_NON_PERSONAL)
	f.defineField("payer", ledgerv1.Classification_CLASSIFICATION_PERSONAL)
	req := f.request(f.debit(world, "1"), f.credit(a, "1"))
	req.TypeCode, req.Metadata = "SALARY", map[string]string{"purpose": "salary", "payer": "Ada"}
	newest := call(t, f.c.PostTransaction, req)
	// Each posting comes with its transaction's header and the fields that
	// are not personal data.
	page := call(t, f.c.ListPostings, &ledgerv1.ListPostingsRequest{AccountId: a, PageSize: 1})
	if h := page.Transactions[newest.TransactionId]; len(page.Transactions) != 1 || h.GetTypeCode() != "SALARY" || fmt.Sprint(h.GetMetadata()) != "map[purpose:salary]" {
		t.Errorf("transactions of the page: %v", page.Transactions)
	}
	for _, c := range []struct {
		beforeSeq int64
		want      []int64
	}{{0, []int64{5, 4}}, {4, []int64{3, 2}}, {2, []int64{1}}, {1, nil}} {
		postings := call(t, f.c.ListPostings, &ledgerv1.ListPostingsRequest{AccountId: a, BeforeSeq: c.beforeSeq, PageSize: 2}).Postings
		var got []int64
		for _, p := range postings {
			got = append(got, p.Seq)
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("before_seq %d: got seqs %v, want %v", c.beforeSeq, got, c.want)
		}
	}
}

// A transaction is found by its id alone in whichever month it was booked,
// seq continues across the month boundary, and the business date is the
// calendar's, not the clock's.
func TestAcrossMonths(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(false)
	january := f.post(f.debit(world, "1"), f.credit(a, "1"))
	f.db.Clock.Set(time.Date(2026, 2, 3, 9, 0, 0, 0, time.UTC))
	february := f.post(f.debit(world, "2"), f.credit(a, "2"))

	for _, resp := range []*ledgerv1.PostTransactionResponse{january, february} {
		txn := call(t, f.c.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: resp.TransactionId})
		if !proto.Equal(txn.BookedAt, resp.BookedAt) || len(txn.Postings) != 2 || txn.Postings[0].BusinessDate != businessDate {
			t.Errorf("GetTransaction(%s): %v", resp.TransactionId, txn)
		}
	}
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		partitions := query[struct{ Partition string }](t, tx, "SELECT tableoid::regclass::text AS partition FROM postings ORDER BY booked_at, account_id")
		if got := fmt.Sprint(partitions); got != "[{postings_y2026m01} {postings_y2026m01} {postings_y2026m02} {postings_y2026m02}]" {
			t.Errorf("partitions of the postings: %s", got)
		}
	})
	f.wantPostings(a, "1 C 1 1", "2 C 2 3")
	f.wantPostings(world, "1 D 1 -1", "2 D 2 -3")
	f.wantCounts(2, 4)

	unknown := id.New(f.db.Clock).String()
	if code := codeOf(f.c.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: unknown}); code != connect.CodeNotFound {
		t.Errorf("unknown transaction: code %v, want not_found", code)
	}
}

func TestTenantBoundary(t *testing.T) {
	e := newEnv(t)
	f := e.seed(t)
	world, a := f.account(false), f.account(false)
	booked := f.post(f.debit(world, "5"), f.credit(a, "5"))

	// No header, and a tenant that was never created.
	bare := ledgerv1connect.NewLedgerServiceClient(http.DefaultClient, e.url)
	if code := codeOf(bare.GetBalances, &ledgerv1.GetBalancesRequest{AccountIds: []string{a}}); code != connect.CodeUnauthenticated {
		t.Errorf("no tenant header: code %v, want unauthenticated", code)
	}
	stranger := e.client(id.New(e.db.Clock))
	if code := codeOf(stranger.CreateEntity, &ledgerv1.CreateEntityRequest{Meta: f.meta(), Code: "X"}); code != connect.CodePermissionDenied {
		t.Errorf("unknown tenant: code %v, want permission_denied", code)
	}

	// Another tenant sees none of it and cannot post to it.
	g := e.seed(t)
	if code := codeOf(g.c.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: booked.TransactionId}); code != connect.CodeNotFound {
		t.Errorf("transaction of another tenant: code %v, want not_found", code)
	}
	if code := codeOf(g.c.GetBalances, &ledgerv1.GetBalancesRequest{AccountIds: []string{a}}); code != connect.CodeNotFound {
		t.Errorf("balance of another tenant: code %v, want not_found", code)
	}
	if code := codeOf(g.c.GetCommand, &ledgerv1.GetCommandRequest{IdempotencyKey: "key-1"}); code != 0 {
		t.Errorf("own command under a key the other tenant also used: code %v", code)
	}
	if got := call(t, g.c.ListPostings, &ledgerv1.ListPostingsRequest{AccountId: a}).Postings; len(got) != 0 {
		t.Errorf("postings of another tenant: %v", got)
	}
	// The ids are f's; the request names them as g.
	if resp := call(t, g.c.PostTransaction, f.request(f.debit(world, "5"), f.credit(a, "5"))); resp.RejectionReason != "account_not_found" {
		t.Errorf("posting to another tenant's accounts: %v", resp)
	}
	f.wantPostings(world, "1 D 5 -5")
	f.wantPostings(a, "1 C 5 5")
	f.wantCounts(1, 2)
	g.wantCounts(0, 0)
}

func TestValidation(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(false)
	for name, classification := range map[string]ledgerv1.Classification{
		"count": ledgerv1.Classification_CLASSIFICATION_NON_PERSONAL, "name": ledgerv1.Classification_CLASSIFICATION_PERSONAL,
	} {
		call(t, f.c.DefineMetadataField, &ledgerv1.DefineMetadataFieldRequest{
			Meta: f.meta(), Field: name, Type: ledgerv1.MetadataType_METADATA_TYPE_INTEGER, Classification: classification,
		})
	}
	call(t, f.c.DefineMetadataField, &ledgerv1.DefineMetadataFieldRequest{
		Meta: f.meta(), Field: "text", Type: ledgerv1.MetadataType_METADATA_TYPE_STRING,
		Classification: ledgerv1.Classification_CLASSIFICATION_NON_PERSONAL,
	})

	for name, c := range map[string]struct {
		change func(*ledgerv1.PostTransactionRequest)
		want   connect.Code
	}{
		"no idempotency key":             {func(r *ledgerv1.PostTransactionRequest) { r.Meta.IdempotencyKey = "" }, connect.CodeInvalidArgument},
		"no actor":                       {func(r *ledgerv1.PostTransactionRequest) { r.Meta.Actor = "" }, connect.CodeInvalidArgument},
		"no meta":                        {func(r *ledgerv1.PostTransactionRequest) { r.Meta = nil }, connect.CodeInvalidArgument},
		"no type code":                   {func(r *ledgerv1.PostTransactionRequest) { r.TypeCode = "" }, connect.CodeInvalidArgument},
		"no postings":                    {func(r *ledgerv1.PostTransactionRequest) { r.Postings = nil }, connect.CodeInvalidArgument},
		"amount zero":                    {func(r *ledgerv1.PostTransactionRequest) { r.Postings[0].Amount = "0" }, connect.CodeInvalidArgument},
		"amount negative":                {func(r *ledgerv1.PostTransactionRequest) { r.Postings[0].Amount = "-5" }, connect.CodeInvalidArgument},
		"amount not canonical":           {func(r *ledgerv1.PostTransactionRequest) { r.Postings[0].Amount = "05" }, connect.CodeInvalidArgument},
		"amount with a fraction":         {func(r *ledgerv1.PostTransactionRequest) { r.Postings[0].Amount = "5.0" }, connect.CodeInvalidArgument},
		"account not an id":              {func(r *ledgerv1.PostTransactionRequest) { r.Postings[0].AccountId = "abc" }, connect.CodeInvalidArgument},
		"no direction":                   {func(r *ledgerv1.PostTransactionRequest) { r.Postings[0].Direction = 0 }, connect.CodeInvalidArgument},
		"unknown direction":              {func(r *ledgerv1.PostTransactionRequest) { r.Postings[0].Direction = 9 }, connect.CodeInvalidArgument},
		"value date not a date":          {func(r *ledgerv1.PostTransactionRequest) { r.Postings[0].ValueDate = "2026-02-30" }, connect.CodeInvalidArgument},
		"floor on a credit":              {func(r *ledgerv1.PostTransactionRequest) { r.Postings[1].MinAvailable = "1" }, connect.CodeInvalidArgument},
		"negative floor":                 {func(r *ledgerv1.PostTransactionRequest) { r.Postings[0].MinAvailable = "-1" }, connect.CodeInvalidArgument},
		"undefined metadata field":       {func(r *ledgerv1.PostTransactionRequest) { r.Metadata = map[string]string{"nope": "1"} }, connect.CodeInvalidArgument},
		"metadata value of another type": {func(r *ledgerv1.PostTransactionRequest) { r.Metadata = map[string]string{"count": "01"} }, connect.CodeInvalidArgument},
		"metadata value with U+0000":     {func(r *ledgerv1.PostTransactionRequest) { r.Metadata = map[string]string{"text": "a\x00b"} }, connect.CodeInvalidArgument},
		"type code with U+0000":          {func(r *ledgerv1.PostTransactionRequest) { r.TypeCode = "a\x00b" }, connect.CodeInvalidArgument},
		"personal value of another type": {func(r *ledgerv1.PostTransactionRequest) { r.Metadata = map[string]string{"name": "x"} }, connect.CodeInvalidArgument},
		"valid":                          {func(r *ledgerv1.PostTransactionRequest) { r.Metadata = map[string]string{"count": "-12"} }, 0},
	} {
		req := f.request(f.debit(world, "5"), f.credit(a, "5"))
		key := req.Meta.IdempotencyKey
		c.change(req)
		if code := codeOf(f.c.PostTransaction, req); code != c.want {
			t.Errorf("%s: code %v, want %v", name, code, c.want)
		}
		// A request that fails leaves no command behind.
		if code := codeOf(f.c.GetCommand, &ledgerv1.GetCommandRequest{IdempotencyKey: key}); (code == 0) != (c.want == 0) {
			t.Errorf("%s: GetCommand code %v", name, code)
		}
	}
	f.wantPostings(world, "1 D 5 -5")
	f.wantPostings(a, "1 C 5 5")
	f.wantCounts(1, 2)
}

func TestRegistry(t *testing.T) {
	f := newEnv(t).seed(t)
	calendar := call(t, f.c.CreateCalendar, &ledgerv1.CreateCalendarRequest{Meta: f.meta(), CurrentBusinessDate: "2026-03-02"}).CalendarId
	asset := func(change func(*ledgerv1.CreateAssetRequest)) *ledgerv1.CreateAssetRequest {
		r := &ledgerv1.CreateAssetRequest{
			Meta: f.meta(), Code: "BTC", Class: ledgerv1.AssetClass_ASSET_CLASS_CRYPTO, Scale: 8, CalendarId: calendar,
		}
		change(r)
		return r
	}
	btc := call(t, f.c.CreateAsset, asset(func(*ledgerv1.CreateAssetRequest) {})).AssetId

	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		got := query[store.Asset](t, tx, "SELECT * FROM assets WHERE asset_id = $1", btc)
		if len(got) != 1 || got[0].Code != "BTC" || got[0].Class != "crypto" || got[0].Scale != 8 ||
			got[0].CalendarID.String() != calendar || got[0].Status != "active" {
			t.Errorf("stored asset: %+v", got)
		}
	})

	for name, c := range map[string]struct {
		req  *ledgerv1.CreateAssetRequest
		want connect.Code
	}{
		"code taken":       {asset(func(*ledgerv1.CreateAssetRequest) {}), connect.CodeAlreadyExists},
		"no code":          {asset(func(r *ledgerv1.CreateAssetRequest) { r.Code = "" }), connect.CodeInvalidArgument},
		"no class":         {asset(func(r *ledgerv1.CreateAssetRequest) { r.Code, r.Class = "X", 0 }), connect.CodeInvalidArgument},
		"scale 39":         {asset(func(r *ledgerv1.CreateAssetRequest) { r.Code, r.Scale = "X", 39 }), connect.CodeInvalidArgument},
		"unknown calendar": {asset(func(r *ledgerv1.CreateAssetRequest) { r.Code, r.CalendarId = "X", f.entity }), connect.CodeFailedPrecondition},
	} {
		if code := codeOf(f.c.CreateAsset, c.req); code != c.want {
			t.Errorf("CreateAsset, %s: code %v, want %v", name, code, c.want)
		}
	}

	open := func(entity, asset string) connect.Code {
		return codeOf(f.c.OpenAccount, &ledgerv1.OpenAccountRequest{Meta: f.meta(), EntityId: entity, AssetId: asset, NormalSide: ledgerv1.Direction_DIRECTION_CREDIT})
	}
	status := func(asset string, s ledgerv1.AssetStatus) connect.Code {
		return codeOf(f.c.SetAssetStatus, &ledgerv1.SetAssetStatusRequest{Meta: f.meta(), AssetId: asset, Status: s})
	}
	// In order: each call is made where it is written.
	for _, c := range []struct {
		name      string
		got, want connect.Code
	}{
		{"open account", open(f.entity, btc), 0},
		{"open account, unknown asset", open(f.entity, f.entity), connect.CodeNotFound},
		{"open account, unknown entity", open(btc, btc), connect.CodeFailedPrecondition},
		{"delist", status(btc, ledgerv1.AssetStatus_ASSET_STATUS_DELISTED), 0},
		{"open account on a delisted asset", open(f.entity, btc), connect.CodeFailedPrecondition},
		{"relist", status(btc, ledgerv1.AssetStatus_ASSET_STATUS_ACTIVE), 0},
		{"open account after relisting", open(f.entity, btc), 0},
		{"status of an unknown asset", status(f.entity, ledgerv1.AssetStatus_ASSET_STATUS_ACTIVE), connect.CodeNotFound},
		{"no status", status(btc, 0), connect.CodeInvalidArgument},
		{"entity code taken", codeOf(f.c.CreateEntity, &ledgerv1.CreateEntityRequest{Meta: f.meta(), Code: "E1"}), connect.CodeAlreadyExists},
		{"calendar date", codeOf(f.c.CreateCalendar, &ledgerv1.CreateCalendarRequest{Meta: f.meta(), CurrentBusinessDate: "15.01.2026"}), connect.CodeInvalidArgument},
		{"metadata field without a type", codeOf(f.c.DefineMetadataField, &ledgerv1.DefineMetadataFieldRequest{
			Meta: f.meta(), Field: "x", Classification: ledgerv1.Classification_CLASSIFICATION_PERSONAL,
		}), connect.CodeInvalidArgument},
	} {
		if c.got != c.want {
			t.Errorf("%s: code %v, want %v", c.name, c.got, c.want)
		}
	}
}

// An error the handler does not know is answered as internal, without the
// database's text (C65).
func TestUnknownErrorHasNoText(t *testing.T) {
	db := ledgertest.New(t)
	pool, err := pgxpool.New(ctx, ledgertest.DSN(db.Name, "ledger_app"))
	if err != nil {
		t.Fatal(err)
	}
	pool.Close() // every transaction now fails with "closed pool"
	mux := http.NewServeMux()
	mux.Handle(api.NewHandler(&tenant.Router{Default: pool}, db.Clock, testWindow, tenant.HeaderResolver{}))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	e := &env{db: db, url: srv.URL}
	_, err = e.client(db.NewTenant(t)).GetBalances(ctx, connect.NewRequest(&ledgerv1.GetBalancesRequest{AccountIds: []string{db.NewTenant(t).String()}}))
	var connectErr *connect.Error
	if !errors.As(err, &connectErr) || connectErr.Code() != connect.CodeInternal || connectErr.Message() != "internal error" {
		t.Errorf("error: %v", err)
	}
}

// A posting with OVERDRAW_FORCE is booked without the funds check, and is
// another request than the same postings without it.
func TestForcedOverdraw(t *testing.T) {
	f := newEnv(t).seed(t)
	world, checked := f.account(false), f.account(true)
	req := f.request(f.debit(checked, "30"), f.credit(world, "30"))
	if resp := call(t, f.c.PostTransaction, req); resp.RejectionReason != "insufficient_funds" {
		t.Fatalf("without the option: %v", resp)
	}
	forced := f.request(f.debit(checked, "30"), f.credit(world, "30"))
	forced.Overdraw = ledgerv1.Overdraw_OVERDRAW_FORCE
	for range 2 {
		if resp := call(t, f.c.PostTransaction, forced); resp.RejectionReason != "" {
			t.Fatalf("forced: %v", resp)
		}
	}
	f.wantPostings(checked, "1 D 30 -30")
	f.wantBalance(checked, "-30", "0", "0", "-30")
	// The option is part of the request: the key of the forced one does not
	// answer the plain one.
	forced.Overdraw = ledgerv1.Overdraw_OVERDRAW_REJECT
	if code := codeOf(f.c.PostTransaction, forced); code != connect.CodeAlreadyExists {
		t.Errorf("the forced key with the option dropped: %v", code)
	}
	// It lifts the funds check and nothing else.
	f.constrain(checked, func(r *ledgerv1.SetAccountConstraintsRequest) { r.BlockDebits = true })
	blocked := f.request(f.debit(checked, "1"), f.credit(world, "1"))
	blocked.Overdraw = ledgerv1.Overdraw_OVERDRAW_FORCE
	if resp := call(t, f.c.PostTransaction, blocked); resp.RejectionReason != "debits_blocked" {
		t.Errorf("forced on a blocked account: %v", resp)
	}
}

// A checked debit-normal account, as a loan's: its limit bounds the debits,
// and no credit takes booked above zero (ch. 2, one sign, two checks).
func TestDebitNormal(t *testing.T) {
	f := newEnv(t).seed(t)
	world, loan := f.account(false), f.debitNormal()
	f.limit(loan, "100")
	reason := func(req *ledgerv1.PostTransactionRequest) string {
		t.Helper()
		return call(t, f.c.PostTransaction, req).RejectionReason
	}
	if r := reason(f.request(f.debit(loan, "100"), f.credit(world, "100"))); r != "" {
		t.Fatalf("a debit up to the limit: %s", r)
	}
	if r := reason(f.request(f.debit(loan, "1"), f.credit(world, "1"))); r != "insufficient_funds" {
		t.Errorf("a debit beyond the limit: %q", r)
	}
	if r := reason(f.request(f.credit(loan, "60"), f.debit(world, "60"))); r != "" {
		t.Fatalf("a repayment: %s", r)
	}
	over := f.request(f.credit(loan, "41"), f.debit(world, "41"))
	if r := reason(over); r != "credit_exceeds_balance" {
		t.Errorf("a credit that takes booked above zero: %q", r)
	}
	// It is no funds check, so the option does not lift it.
	forced := f.request(f.credit(loan, "41"), f.debit(world, "41"))
	forced.Overdraw = ledgerv1.Overdraw_OVERDRAW_FORCE
	if r := reason(forced); r != "credit_exceeds_balance" {
		t.Errorf("forced: %q", r)
	}
	if r := reason(f.request(f.credit(loan, "40"), f.debit(world, "40"))); r != "" {
		t.Fatalf("the last repayment: %s", r)
	}
	f.wantPostings(loan, "1 D 100 -100", "2 C 60 -40", "3 C 40 0")
	f.wantBalance(loan, "0", "0", "0", "100")
	f.wantPostings(world, "1 C 100 100", "2 D 60 40", "3 D 40 0")
}

// The idempotency window (ch. 10): a command is refused on its issue time
// before anything else, a replay inside the window answers from the store,
// and a key that was dropped is never executed again.
func TestIdempotencyWindow(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(false)
	now := f.db.Clock.Now
	issuedAt := func(req *ledgerv1.PostTransactionRequest, at time.Time) *ledgerv1.PostTransactionRequest {
		req.Meta.IssuedAt = timestamppb.New(at)
		return req
	}
	for what, at := range map[string]time.Time{
		"longer ago than the window":  now().Add(-testWindow.Window - time.Second),
		"further ahead than the skew": now().Add(testWindow.Skew + time.Second),
	} {
		if code := codeOf(f.c.PostTransaction, issuedAt(f.request(f.debit(world, "1"), f.credit(a, "1")), at)); code != connect.CodeOutOfRange {
			t.Errorf("issued %s: %v, want out_of_range", what, code)
		}
	}
	unset := f.request(f.debit(world, "1"), f.credit(a, "1"))
	unset.Meta.IssuedAt = nil
	if code := codeOf(f.c.PostTransaction, unset); code != connect.CodeInvalidArgument {
		t.Errorf("without an issue time: %v", code)
	}
	if resp := call(t, f.c.PostTransaction, issuedAt(f.request(f.debit(world, "1"), f.credit(a, "1")), now().Add(-testWindow.Window))); resp.RejectionReason != "" {
		t.Errorf("issued exactly the window ago: %v", resp)
	}

	req := f.request(f.debit(world, "10"), f.credit(a, "10"))
	first := call(t, f.c.PostTransaction, req)
	// Inside the window: the stored response, and nothing booked.
	f.db.Clock.Advance(testWindow.Window - time.Minute)
	if again := call(t, f.c.PostTransaction, req); !proto.Equal(again, first) {
		t.Errorf("replay inside the window: %v, want %v", again, first)
	}
	// Past the window, with the key still kept: the replay is refused on its
	// issue time. A sender that stamps the retry anew gets the stored
	// response, because the key is kept for the margin.
	f.db.Clock.Advance(2 * time.Minute)
	if code := codeOf(f.c.PostTransaction, req); code != connect.CodeOutOfRange {
		t.Errorf("replay past the window: %v, want out_of_range", code)
	}
	restamped := proto.Clone(req).(*ledgerv1.PostTransactionRequest)
	restamped.Meta.IssuedAt = timestamppb.New(now())
	if again := call(t, f.c.PostTransaction, restamped); !proto.Equal(again, first) {
		t.Errorf("the key inside the margin under a new issue time: %v, want %v", again, first)
	}
	f.wantPostings(a, "1 C 1 1", "2 C 10 11")

	// Past window and margin, the key's day dropped as ledger maintain does.
	f.db.Clock.Advance(testWindow.Margin + 24*time.Hour)
	dropped, err := db.DropKeyPartitions(ctx, f.db.Owner, now().Add(-testWindow.Window-testWindow.Margin))
	if err != nil || len(dropped) == 0 {
		t.Fatalf("drop: %v, %v", dropped, err)
	}
	if code := codeOf(f.c.PostTransaction, req); code != connect.CodeOutOfRange {
		t.Errorf("replay after its key was dropped: %v, want out_of_range", code)
	}
	f.wantPostings(a, "1 C 1 1", "2 C 10 11")
	// The log still answers for the key.
	if got := call(t, f.c.GetCommand, &ledgerv1.GetCommandRequest{IdempotencyKey: req.Meta.IdempotencyKey}); got.TransactionId != first.TransactionId {
		t.Errorf("GetCommand after the drop: %v", got)
	}
	// The key is free again: a command issued now under it is a new one.
	reused := f.request(f.debit(world, "5"), f.credit(a, "5"))
	reused.Meta.IdempotencyKey = req.Meta.IdempotencyKey
	if resp := call(t, f.c.PostTransaction, reused); resp.RejectionReason != "" || resp.TransactionId == first.TransactionId {
		t.Errorf("the key reused after the window: %v", resp)
	}
	f.wantPostings(a, "1 C 1 1", "2 C 10 11", "3 C 5 16")
	if got := call(t, f.c.GetCommand, &ledgerv1.GetCommandRequest{IdempotencyKey: req.Meta.IdempotencyKey}); got.TransactionId == first.TransactionId {
		t.Errorf("GetCommand answers with the older of two commands under the key")
	}
}
