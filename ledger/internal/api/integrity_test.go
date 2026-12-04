package api_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/ledger/internal/chain"
	"github.com/raphi011/cbs/ledger/internal/monitor"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/ledger/ledgertest"
)

func (f *fixture) closeDay(date, next string) *ledgerv1.CloseDayResponse {
	f.t.Helper()
	return call(f.t, f.c.CloseDay, &ledgerv1.CloseDayRequest{Meta: f.meta(), CalendarId: f.calendar, BusinessDate: date, NextBusinessDate: next})
}

// asOwner runs one statement as ledger_owner, which may change any row: the
// way a test damages the database, and repairs it.
func (f *fixture) asOwner(sql string, args ...any) {
	f.t.Helper()
	if rows, err := ledgertest.Exec(f.db.Owner, f.tenantID, sql, args...); err != nil || rows == 0 {
		f.t.Fatalf("%s: %d rows, %v", sql, rows, err)
	}
}

func (f *fixture) defineField(name string, classification ledgerv1.Classification) {
	f.t.Helper()
	call(f.t, f.c.DefineMetadataField, &ledgerv1.DefineMetadataFieldRequest{
		Meta: f.meta(), Field: name, Type: ledgerv1.MetadataType_METADATA_TYPE_STRING, Classification: classification,
	})
}

func (f *fixture) businessDates(account string) (out []string) {
	f.t.Helper()
	postings := call(f.t, f.c.ListPostings, &ledgerv1.ListPostingsRequest{AccountId: account, PageSize: 1000}).Postings
	for _, posting := range slices.Backward(postings) { // oldest first
		out = append(out, posting.BusinessDate)
	}
	return out
}

func TestCloseDay(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(false)
	f.post(f.debit(world, "1"), f.credit(a, "1"))

	wantReason(t, "close a date that is not the current one", f.closeDay("2026-01-14", "2026-01-15"), "business_date_not_current")
	req := &ledgerv1.CloseDayRequest{Meta: f.meta(), CalendarId: f.calendar, BusinessDate: businessDate, NextBusinessDate: "2026-01-19"}
	closed := call(t, f.c.CloseDay, req)
	if closed.RejectionReason != "" || closed.CurrentBusinessDate != "2026-01-19" {
		t.Fatalf("CloseDay: %v", closed)
	}
	if again := call(t, f.c.CloseDay, req); again.CurrentBusinessDate != "2026-01-19" || again.RejectionReason != "" {
		t.Errorf("replay of CloseDay: %v", again)
	}
	wantReason(t, "close the same date again", f.closeDay(businessDate, "2026-01-19"), "business_date_not_current")
	wantReason(t, "unknown calendar", call(t, f.c.CloseDay, &ledgerv1.CloseDayRequest{
		Meta: f.meta(), CalendarId: f.account(false), BusinessDate: businessDate, NextBusinessDate: "2026-01-19", // an id that is no calendar
	}), "calendar_not_found")
	for name, next := range map[string]string{"next date equal": "2026-01-19", "next date earlier": "2026-01-18", "no next date": ""} {
		bad := &ledgerv1.CloseDayRequest{Meta: f.meta(), CalendarId: f.calendar, BusinessDate: "2026-01-19", NextBusinessDate: next}
		if code := codeOf(f.c.CloseDay, bad); code != connect.CodeInvalidArgument {
			t.Errorf("%s: code %v, want invalid_argument", name, code)
		}
	}

	// What is booked after the close carries the new date; a hold still works.
	f.post(f.debit(world, "2"), f.credit(a, "2"))
	f.hold(a, earmark, "1")
	if got := fmt.Sprint(f.businessDates(a)); got != "[2026-01-15 2026-01-19]" {
		t.Errorf("business dates of the postings: %s", got)
	}
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		closes := query[store.DayClose](t, tx, "SELECT * FROM day_closes")
		if len(closes) != 1 || closes[0].CalendarID.String() != f.calendar || closes[0].BusinessDate.Time.Format(time.DateOnly) != businessDate ||
			closes[0].NextBusinessDate.Time.Format(time.DateOnly) != "2026-01-19" || !closes[0].ClosedAt.Time.Equal(f.db.Clock.Now()) {
			t.Errorf("day_closes: %+v", closes)
		}
	})
	f.wantCounts(2, 4)
}

// P11: with CloseDay racing postings, business_date never decreases along
// an account's seq.
func TestCloseDayRacesPostings(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(false)
	const workers, posts, closes = 3, 40, 12 // the pool has 4 connections
	var requests [workers][]*ledgerv1.PostTransactionRequest
	for w := range requests {
		for range posts {
			requests[w] = append(requests[w], f.request(f.debit(world, "1"), f.credit(a, "1")))
		}
	}
	day, _ := time.Parse(time.DateOnly, businessDate)
	var closeRequests []*ledgerv1.CloseDayRequest
	for i := range closes {
		closeRequests = append(closeRequests, &ledgerv1.CloseDayRequest{
			Meta: f.meta(), CalendarId: f.calendar,
			BusinessDate: day.AddDate(0, 0, i).Format(time.DateOnly), NextBusinessDate: day.AddDate(0, 0, i+1).Format(time.DateOnly),
		})
	}

	var wg sync.WaitGroup
	for w := range requests {
		wg.Go(func() {
			for _, req := range requests[w] {
				if resp, err := f.c.PostTransaction(ctx, connect.NewRequest(req)); err != nil || resp.Msg.RejectionReason != "" {
					t.Errorf("post: %v, %v", resp, err)
					return
				}
			}
		})
	}
	wg.Go(func() {
		for _, req := range closeRequests {
			time.Sleep(2 * time.Millisecond)
			if resp, err := f.c.CloseDay(ctx, connect.NewRequest(req)); err != nil || resp.Msg.RejectionReason != "" {
				t.Errorf("close: %v, %v", resp, err)
				return
			}
		}
	})
	wg.Wait()

	for _, account := range []string{world, a} {
		dates := f.businessDates(account)
		distinct := map[string]bool{}
		for i, date := range dates {
			distinct[date] = true
			if i > 0 && date < dates[i-1] {
				t.Fatalf("account %s: seq %d has business date %s after %s", account, i+1, date, dates[i-1])
			}
		}
		if len(distinct) < 3 {
			t.Errorf("account %s: postings fell on %d business dates: the race proves little", account, len(distinct))
		}
	}
	f.wantCounts(workers*posts, 2*workers*posts)
}

// CloseDay waits for a posting that has read the business date and has not
// committed. The race above rarely shows it: a posting that read the old
// date is also ahead in the queue for the balance lock.
func TestCloseDayWaitsForPosting(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(false)
	posted, closed := make(chan *ledgerv1.PostTransactionResponse, 1), make(chan struct{})
	post, closeDay := f.request(f.debit(world, "1"), f.credit(a, "1")), &ledgerv1.CloseDayRequest{
		Meta: f.meta(), CalendarId: f.calendar, BusinessDate: businessDate, NextBusinessDate: "2026-01-16",
	}
	waiting := func(tx pgx.Tx, n int) {
		for deadline := time.Now().Add(5 * time.Second); count(t, tx, "pg_locks WHERE NOT granted") < n && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
	}
	// The test holds a balance lock, so the posting stops after it has read
	// the date. The pool has 4 connections; this transaction holds one.
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, "SELECT 1 FROM balances WHERE account_id = $1 FOR UPDATE", a); err != nil {
			t.Fatalf("lock balance: %v", err)
		}
		go func() { posted <- call(t, f.c.PostTransaction, post) }()
		waiting(tx, 1)
		go func() {
			defer close(closed)
			wantReason(t, "close", call(t, f.c.CloseDay, closeDay), "")
		}()
		waiting(tx, 2)
		select {
		case <-closed:
			t.Error("CloseDay committed while a posting that read the old date was open")
		default:
		}
	})
	<-closed
	if resp := <-posted; resp.RejectionReason != "" || resp.Postings[0].BusinessDate != businessDate {
		t.Errorf("the posting that read the old date: %v", resp)
	}

	// The other way round: a posting that waits for a close reads the date
	// only afterwards. The test plays the close and holds its lock.
	post = f.request(f.debit(world, "1"), f.credit(a, "1"))
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		err := store.New(tx).LockCalendarForClose(ctx, store.LockCalendarForCloseParams{TenantID: f.tenantID, CalendarID: mustID(t, f.calendar)})
		if err != nil {
			t.Fatalf("lock calendar: %v", err)
		}
		if _, err := tx.Exec(ctx, "UPDATE calendars SET current_business_date = '2026-01-20' WHERE calendar_id = $1", f.calendar); err != nil {
			t.Fatalf("move the calendar: %v", err)
		}
		go func() { posted <- call(t, f.c.PostTransaction, post) }()
		waiting(tx, 1)
	})
	<-posted
	if got := fmt.Sprint(f.businessDates(a)); got != "[2026-01-15 2026-01-20]" {
		t.Errorf("business dates of the postings: %s", got)
	}
	f.wantCounts(2, 4)
}

// history books postings in two months on a and b, some with metadata, a
// capture and a reversal, and returns the id of the first transaction, which
// carries a personal and a non-personal field.
func (f *fixture) history(world, a, b string) (first string) {
	f.t.Helper()
	f.defineField("purpose", ledgerv1.Classification_CLASSIFICATION_NON_PERSONAL)
	f.defineField("payer", ledgerv1.Classification_CLASSIFICATION_PERSONAL)
	req := f.request(f.debit(world, "100"), f.credit(a, "100"))
	req.Metadata = map[string]string{"purpose": "salary", "payer": "Ada Lovelace"}
	first = call(f.t, f.c.PostTransaction, req).TransactionId
	h := f.hold(a, authorisation, "30")
	wantReason(f.t, "capture", f.capture(a, h, "20", release, b), "")
	f.db.Clock.Set(time.Date(2026, 2, 3, 9, 0, 0, 0, time.UTC))
	transfer := f.post(f.debit(a, "10"), f.credit(b, "10"))
	wantReason(f.t, "reversal", call(f.t, f.c.ReverseTransaction, &ledgerv1.ReverseTransactionRequest{
		Meta: f.meta(), TransactionId: transfer.TransactionId, Overdraw: ledgerv1.Overdraw_OVERDRAW_REJECT,
	}), "")
	return first
}

// P6: VerifyChain passes on a chain that spans a month boundary, and fails
// when one value of a row it covers is changed.
func TestVerifyChain(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a, b, empty := f.account(false), f.account(true), f.account(true), f.account(true)
	first := f.history(world, a, b)
	verify := func(account string) *ledgerv1.VerifyChainResponse {
		t.Helper()
		return call(t, f.c.VerifyChain, &ledgerv1.VerifyChainRequest{AccountId: account})
	}
	for account, postings := range map[string]int64{world: 1, a: 4, b: 3, empty: 0} {
		if got := verify(account); !got.Valid || got.Postings != postings || got.Failure != "" {
			t.Errorf("VerifyChain(%s): %v, want valid with %d postings", account, got, postings)
		}
	}
	if code := codeOf(f.c.VerifyChain, &ledgerv1.VerifyChainRequest{AccountId: f.calendar}); code != connect.CodeNotFound {
		t.Errorf("unknown account: code %v, want not_found", code)
	}

	flip := func(column string) string {
		return fmt.Sprintf("%s = set_byte(%s, 0, get_byte(%s, 0) # 1)", column, column, column)
	}
	for name, c := range map[string]struct{ damage, repair string }{
		"amount":        {"UPDATE postings SET amount = amount + 1 WHERE account_id = $1 AND seq = 2", "UPDATE postings SET amount = amount - 1 WHERE account_id = $1 AND seq = 2"},
		"balance after": {"UPDATE postings SET balance_after = balance_after + 1 WHERE account_id = $1 AND seq = 4", "UPDATE postings SET balance_after = balance_after - 1 WHERE account_id = $1 AND seq = 4"},
		"direction":     {"UPDATE postings SET direction = 'D' WHERE account_id = $1 AND seq = 1", "UPDATE postings SET direction = 'C' WHERE account_id = $1 AND seq = 1"},
		"value date":    {"UPDATE postings SET value_date = value_date + 1 WHERE account_id = $1 AND seq = 3", "UPDATE postings SET value_date = value_date - 1 WHERE account_id = $1 AND seq = 3"},
		"business date": {"UPDATE postings SET business_date = business_date + 1 WHERE account_id = $1 AND seq = 3", "UPDATE postings SET business_date = business_date - 1 WHERE account_id = $1 AND seq = 3"},
		"posting hash":  {"UPDATE postings SET " + flip("hash") + " WHERE account_id = $1 AND seq = 1", ""},
		"last posting hash and head": {
			"WITH p AS (UPDATE postings SET " + flip("hash") + " WHERE account_id = $1 AND seq = 4) UPDATE balances SET " + flip("last_hash") + " WHERE account_id = $1", "",
		},
		"seq gap":   {"UPDATE postings SET seq = 9 WHERE account_id = $1 AND seq = 4", "UPDATE postings SET seq = 4 WHERE account_id = $1 AND seq = 9"},
		"head hash": {"UPDATE balances SET " + flip("last_hash") + " WHERE account_id = $1", ""},
		"head seq":  {"UPDATE balances SET last_seq = last_seq - 1 WHERE account_id = $1", "UPDATE balances SET last_seq = last_seq + 1 WHERE account_id = $1"},
		"booked":    {"UPDATE balances SET booked = booked + 1 WHERE account_id = $1", "UPDATE balances SET booked = booked - 1 WHERE account_id = $1"},
		"type code": {
			"UPDATE transactions SET type_code = 'FEE' WHERE transaction_id = $2",
			"UPDATE transactions SET type_code = 'TRANSFER' WHERE transaction_id = $2",
		},
		"actor": {
			"UPDATE transactions SET actor = 'mallory' WHERE transaction_id = $2",
			"UPDATE transactions SET actor = 'test' WHERE transaction_id = $2",
		},
		"metadata value": {
			`UPDATE transactions SET metadata = jsonb_set(metadata, '{purpose,value}', '"bonus"') WHERE transaction_id = $2`,
			`UPDATE transactions SET metadata = jsonb_set(metadata, '{purpose,value}', '"salary"') WHERE transaction_id = $2`,
		},
		"header hash":         {"UPDATE transactions SET " + flip("header_hash") + " WHERE transaction_id = $2", ""},
		"metadata hash":       {"UPDATE transactions SET " + flip("metadata_hash") + " WHERE transaction_id = $2", ""},
		"personal ciphertext": {"UPDATE transaction_pii SET " + flip("ciphertext") + " WHERE transaction_id = $2", ""},
		"transaction deleted": {
			"UPDATE transactions SET booked_at = booked_at + interval '1 microsecond' WHERE transaction_id = $2",
			"UPDATE transactions SET booked_at = booked_at - interval '1 microsecond' WHERE transaction_id = $2",
		},
	} {
		if c.repair == "" {
			c.repair = c.damage // a flipped bit is flipped back
		}
		// Every statement names both parameters so one call fits all.
		const both = " AND ($1::uuid, $2::uuid) IS NOT NULL"
		f.asOwner(c.damage+both, a, first)
		if got := verify(a); got.Valid || got.Failure == "" {
			t.Errorf("%s changed: VerifyChain says %v", name, got)
		}
		f.asOwner(c.repair+both, a, first)
		if got := verify(a); !got.Valid {
			t.Fatalf("%s repaired: VerifyChain says %v", name, got)
		}
	}

	// A value that is gone looks like a redacted one, and only a personal
	// field is ever redacted.
	var metadata []byte
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		metadata = query[store.Transaction](t, tx, "SELECT * FROM transactions WHERE transaction_id = $1", first)[0].Metadata
	})
	f.asOwner("UPDATE transactions SET metadata = metadata - 'purpose' WHERE transaction_id = $1", first)
	if got := verify(a); got.Valid || got.Failure == "" {
		t.Errorf("non-personal metadata value removed: VerifyChain says %v", got)
	}
	f.asOwner("UPDATE transactions SET metadata = $2 WHERE transaction_id = $1", first, metadata)
	if got := verify(a); !got.Valid {
		t.Fatalf("metadata value restored: VerifyChain says %v", got)
	}
	f.wantCounts(4, 8)
}

// P10: a personal field is stored encrypted, only the redaction role can
// delete it, and the chain verifies before and after.
func TestRedaction(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a, b := f.account(false), f.account(true), f.account(true)
	first := f.history(world, a, b)
	verify := func(when string) {
		t.Helper()
		if got := call(t, f.c.VerifyChain, &ledgerv1.VerifyChainRequest{AccountId: a}); !got.Valid {
			t.Fatalf("%s: VerifyChain says %v", when, got)
		}
	}
	verify("before redaction")

	if txn := call(t, f.c.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: first}); fmt.Sprint(txn.Metadata) != "map[purpose:salary]" {
		t.Errorf("metadata of the transaction: %v", txn.Metadata)
	}
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		rows := query[store.TransactionPii](t, tx, "SELECT * FROM transaction_pii")
		if len(rows) != 1 || rows[0].TransactionID.String() != first || rows[0].Field != "payer" || rows[0].KeyID != "k1" ||
			bytes.Contains(rows[0].Ciphertext, []byte("Ada")) {
			t.Fatalf("transaction_pii: %+v", rows)
		}
		if _, value, err := chain.OpenField(ctx, testKeys, rows[0]); err != nil || value != "Ada Lovelace" {
			t.Errorf("decrypted personal field: %q, %v", value, err)
		}
		// The ciphertext belongs to its row: it does not open as another field's.
		rows[0].Field = "purpose"
		if _, _, err := chain.OpenField(ctx, testKeys, rows[0]); err == nil {
			t.Error("the ciphertext opened under another field name")
		}
		txn := query[store.Transaction](t, tx, "SELECT * FROM transactions WHERE transaction_id = $1", first)[0]
		var hashes map[string]string
		_ = json.Unmarshal(txn.MetadataFieldHashes, &hashes)
		if bytes.Contains(txn.Metadata, []byte("payer")) || len(hashes) != 2 || len(hashes["payer"]) != 64 {
			t.Errorf("transaction row: metadata %s, field hashes %s", txn.Metadata, txn.MetadataFieldHashes)
		}
	})

	const redact = "DELETE FROM transaction_pii WHERE transaction_id = $1 AND field = 'payer'"
	var pgErr *pgconn.PgError
	if _, err := ledgertest.Exec(f.db.App, f.tenantID, redact, first); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Errorf("delete as ledger_app: %v, want a permission error", err)
	}
	if rows, err := ledgertest.Exec(f.db.Redaction, f.tenantID, redact, first); err != nil || rows != 1 {
		t.Fatalf("delete as ledger_redaction: %d rows, %v", rows, err)
	}
	verify("after redaction")
	f.wantCounts(4, 8)

	// A service without a key provider refuses the field and books the rest.
	g := newEnvWith(t, nil).seed(t)
	g.defineField("payer", ledgerv1.Classification_CLASSIFICATION_PERSONAL)
	world, a = g.account(false), g.account(false)
	req := g.request(g.debit(world, "1"), g.credit(a, "1"))
	req.Metadata = map[string]string{"payer": "Ada Lovelace"}
	if code := codeOf(g.c.PostTransaction, req); code != connect.CodeUnimplemented {
		t.Errorf("personal field without a key provider: code %v, want unimplemented", code)
	}
	g.wantCounts(0, 0)
}

func TestRoots(t *testing.T) {
	e := newEnv(t)
	f, g := e.seed(t), e.seed(t)
	world, a, b := f.account(false), f.account(true), f.account(true)
	f.history(world, a, b)
	g.post(g.debit(g.account(false), "5"), g.credit(g.account(false), "5"))

	seed := bytes.Repeat([]byte{3}, 32)
	keyFile := filepath.Join(t.TempDir(), "root.key")
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(seed)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	signer, err := chain.LoadKeySigner(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := chain.CutRoots(ctx, e.router, e.db.Clock, signer, chain.DirSink(dir)); err != nil {
		t.Fatalf("CutRoots: %v", err)
	}
	read := func(f *fixture, want int) (root chain.Root) {
		t.Helper()
		files, _ := filepath.Glob(filepath.Join(dir, f.tenantID.String(), "*.json"))
		if len(files) != want {
			t.Fatalf("tenant %s has %d roots in the sink, want %d", f.tenantID, len(files), want)
		}
		b, _ := os.ReadFile(files[0])
		if err := json.Unmarshal(b, &root); err != nil {
			t.Fatal(err)
		}
		return root
	}
	root, other := read(f, 1), read(g, 1)
	if len(root.Manifest) != 3 || len(other.Manifest) != 2 || root.TenantID != f.tenantID || !root.CutAt.Equal(e.db.Clock.Now()) || root.KeyID != signer.KeyID() {
		t.Fatalf("roots: %+v, %+v", root, other)
	}
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		rows := query[store.ChainRoot](t, tx, "SELECT * FROM chain_roots")
		if len(rows) != 1 || rows[0].RootID != root.RootID || !bytes.Equal(rows[0].RootHash, root.RootHash) ||
			!bytes.Equal(rows[0].Signature, root.Signature) || rows[0].KeyID != root.KeyID || !rows[0].CutAt.Time.Equal(root.CutAt) {
			t.Errorf("chain_roots: %+v", rows)
		}
	})

	// The root stays valid for the ledger as it grows.
	f.post(f.debit(a, "1"), f.credit(b, "1"))
	restore := func(root chain.Root) (err error) {
		f.inTx(t, f.tenantID, func(tx pgx.Tx) {
			err = chain.VerifyRestore(ctx, store.New(tx), testKeys, root, signer.Public())
		})
		return err
	}
	if err := restore(root); err != nil {
		t.Fatalf("VerifyRestore: %v", err)
	}
	// A posting from before the cut is changed.
	f.asOwner("UPDATE postings SET amount = amount + 1 WHERE account_id = $1 AND seq = 1", a)
	if err := restore(root); !errors.Is(err, chain.ErrBroken) {
		t.Errorf("VerifyRestore over a changed posting: %v", err)
	}
	f.asOwner("UPDATE postings SET amount = amount - 1 WHERE account_id = $1 AND seq = 1", a)
	// Postings after the cut are lost: the restore is older than the root.
	f.asOwner("UPDATE postings SET seq = 99 WHERE account_id = $1 AND seq = $2", a, root.Manifest[indexOf(root, a)].LastSeq)
	if err := restore(root); !errors.Is(err, chain.ErrBroken) {
		t.Errorf("VerifyRestore over a ledger that ends before the cut: %v", err)
	}
	f.asOwner("UPDATE postings SET seq = $2 WHERE account_id = $1 AND seq = 99", a, root.Manifest[indexOf(root, a)].LastSeq)
	if err := restore(root); err != nil {
		t.Fatalf("VerifyRestore after the repair: %v", err)
	}

	// A root that was changed, or signed with another key, is refused.
	forged := root
	forged.Manifest = append([]chain.Head{}, root.Manifest...)
	forged.Manifest[0].LastSeq++
	if err := forged.Verify(signer.Public()); !errors.Is(err, chain.ErrBroken) {
		t.Errorf("root with a changed manifest: %v", err)
	}
	stranger, _ := chain.NewKeySigner(bytes.Repeat([]byte{4}, 32))
	if err := root.Verify(stranger.Public()); !errors.Is(err, chain.ErrBroken) {
		t.Errorf("root checked with another key: %v", err)
	}
	if err := other.Verify(signer.Public()); err != nil {
		t.Errorf("root of the other tenant: %v", err)
	}
	if _, err := chain.NewKeySigner([]byte{1}); err == nil {
		t.Error("a signer with a short seed")
	}

	e.db.Clock.Advance(time.Hour)
	if err := chain.CutRoots(ctx, e.router, e.db.Clock, signer, chain.DirSink(dir)); err != nil {
		t.Fatalf("second CutRoots: %v", err)
	}
	read(f, 2)
}

func indexOf(root chain.Root, account string) int {
	for i, h := range root.Manifest {
		if h.AccountID.String() == account {
			return i
		}
	}
	panic("account is not in the manifest")
}

func TestMonitor(t *testing.T) {
	e := newEnv(t)
	f, g := e.seed(t), e.seed(t)
	world, a, b := f.account(false), f.account(true), f.account(true)
	first := f.history(world, a, b)
	h := f.hold(a, earmark, "5")
	f.hold(a, authorisation, "3")
	g.post(g.debit(g.account(false), "5"), g.credit(g.account(false), "5"))
	run := func() error {
		return monitor.Run(ctx, e.router, e.db.Clock, testKeys, monitor.Options{Sample: 100, Window: 30 * 24 * time.Hour})
	}
	if err := run(); err != nil {
		t.Fatalf("monitor on a sound ledger: %v", err)
	}

	for name, c := range map[string]struct{ damage, repair string }{
		"books do not sum to zero": {"UPDATE balances SET booked = booked + 1 WHERE account_id = $1", "UPDATE balances SET booked = booked - 1 WHERE account_id = $1"},
		"booked is not the sum of the postings": {
			"UPDATE balances SET booked = booked + CASE WHEN account_id = $1 THEN 1 ELSE -1 END WHERE account_id IN ($1, $2)",
			"UPDATE balances SET booked = booked - CASE WHEN account_id = $1 THEN 1 ELSE -1 END WHERE account_id IN ($1, $2)",
		},
		"unbalanced transaction": {
			"UPDATE postings SET amount = amount + 1 WHERE transaction_id = $3 AND account_id = $1",
			"UPDATE postings SET amount = amount - 1 WHERE transaction_id = $3 AND account_id = $1",
		},
		"chain":                   {"UPDATE postings SET value_date = value_date + 1 WHERE account_id = $1 AND seq = 1", "UPDATE postings SET value_date = value_date - 1 WHERE account_id = $1 AND seq = 1"},
		"reserved":                {"UPDATE balances SET reserved = reserved + 1 WHERE account_id = $1", "UPDATE balances SET reserved = reserved - 1 WHERE account_id = $1"},
		"pending debit":           {"UPDATE balances SET pending_debit = pending_debit + 1 WHERE account_id = $1", "UPDATE balances SET pending_debit = pending_debit - 1 WHERE account_id = $1"},
		"hold amount":             {"UPDATE open_holds SET amount = amount + 1 WHERE hold_id = $4", "UPDATE open_holds SET amount = amount - 1 WHERE hold_id = $4"},
		"hold behind its events":  {"UPDATE open_holds SET last_event_seq = last_event_seq + 1 WHERE hold_id = $4", "UPDATE open_holds SET last_event_seq = last_event_seq - 1 WHERE hold_id = $4"},
		"hold open after its end": {"UPDATE hold_events SET event = 'released' WHERE hold_id = $4", "UPDATE hold_events SET event = 'created' WHERE hold_id = $4"},
	} {
		// Every statement names all four parameters so one call fits all.
		const all = " AND ($1::uuid, $2::uuid, $3::uuid, $4::uuid) IS NOT NULL"
		f.asOwner(c.damage+all, a, b, first, h)
		if err := run(); !errors.Is(err, monitor.ErrViolation) {
			t.Errorf("%s: monitor says %v", name, err)
		}
		f.asOwner(c.repair+all, a, b, first, h)
		if err := run(); err != nil {
			t.Fatalf("%s repaired: monitor says %v", name, err)
		}
	}

	// A transaction older than the window is not looked at for balance.
	f.asOwner("UPDATE postings SET amount = amount + 1, balance_after = balance_after + 1 WHERE transaction_id = $1 AND account_id = $2", first, world)
	narrow := monitor.Options{Sample: 0, Window: time.Hour} // the clock is in February, the posting in January
	if err := monitor.Run(ctx, e.router, e.db.Clock, testKeys, narrow); err != nil {
		t.Errorf("monitor with a window after the damage and no sample: %v", err)
	}
	if err := run(); !errors.Is(err, monitor.ErrViolation) {
		t.Errorf("monitor with a window over the damage: %v", err)
	}
	f.asOwner("UPDATE postings SET amount = amount - 1, balance_after = balance_after - 1 WHERE transaction_id = $1 AND account_id = $2", first, world)

	// Partitions exist through January 2027: in November the second month ahead is missing.
	e.db.Clock.Set(time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC))
	if err := run(); err != nil {
		t.Errorf("monitor in October: %v", err)
	}
	e.db.Clock.Set(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if err := run(); !errors.Is(err, monitor.ErrViolation) {
		t.Errorf("monitor with one future month of partitions: %v", err)
	}
}

// An idempotency key shaped like a calendar's lock key does not take that
// calendar's lock: the key of the command lock has a namespace of its own.
func TestIdempotencyKeyIsNotACalendarLock(t *testing.T) {
	f := newEnv(t).seed(t)
	meta := f.meta()
	meta.IdempotencyKey = ":calendar:" + f.calendar
	done := make(chan struct{})
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		err := store.New(tx).LockCalendarForClose(ctx, store.LockCalendarForCloseParams{TenantID: f.tenantID, CalendarID: mustID(t, f.calendar)})
		if err != nil {
			t.Fatalf("lock calendar: %v", err)
		}
		go func() {
			defer close(done)
			call(t, f.c.CreateEntity, &ledgerv1.CreateEntityRequest{Meta: meta, Code: "E-LOCK"})
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("a command waited for the lock of the calendar its idempotency key names")
		}
	})
	<-done
}
