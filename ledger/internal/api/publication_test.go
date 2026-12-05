package api_test

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/ledger/ledgertest"
)

// change is one decoded row: the relation it was published under and its
// columns as text.
type change struct {
	relation string
	row      map[string]string
}

// decoded is one database transaction as the publication shows it.
type decoded struct {
	commit  pglogrepl.LSN
	changes []change
}

func (d decoded) of(relation string) (rows []map[string]string) {
	for _, c := range d.changes {
		if c.relation == relation {
			rows = append(rows, c.row)
		}
	}
	return rows
}

// decodeUntil reads the slot through pgoutput and returns the transactions in
// the order they arrive, up to and including the one that wrote the commands
// row of lastKey.
func decodeUntil(t *testing.T, conn *pgconn.PgConn, slot, lastKey string) (out []decoded) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := pglogrepl.StartReplication(ctx, conn, slot, 0, pglogrepl.StartReplicationOptions{
		PluginArgs: []string{"proto_version '1'", "publication_names 'ledger_events'"},
	})
	if err != nil {
		t.Fatalf("start replication: %v", err)
	}
	relations := map[uint32]*pglogrepl.RelationMessage{}
	row := func(relationID uint32, tuple *pglogrepl.TupleData) change {
		rel := relations[relationID]
		c := change{relation: rel.Namespace + "." + rel.RelationName, row: map[string]string{}}
		for i, col := range tuple.Columns {
			switch col.DataType {
			case pglogrepl.TupleDataTypeText:
				c.row[rel.Columns[i].Name] = string(col.Data)
			case pglogrepl.TupleDataTypeNull:
			default:
				t.Fatalf("%s.%s: column sent as %q, want text or null", c.relation, rel.Columns[i].Name, col.DataType)
			}
		}
		return c
	}
	var current decoded
	last := false
	for {
		raw, err := conn.ReceiveMessage(ctx)
		if err != nil {
			t.Fatalf("receive: %v (%d transactions decoded, key %s not among them)", err, len(out), lastKey)
		}
		data, ok := raw.(*pgproto3.CopyData)
		if !ok {
			t.Fatalf("unexpected message %T: %+v", raw, raw)
		}
		if data.Data[0] != pglogrepl.XLogDataByteID {
			continue // keepalive
		}
		xld, err := pglogrepl.ParseXLogData(data.Data[1:])
		if err != nil {
			t.Fatal(err)
		}
		msg, err := pglogrepl.Parse(xld.WALData)
		if err != nil {
			t.Fatal(err)
		}
		switch m := msg.(type) {
		case *pglogrepl.RelationMessage:
			relations[m.RelationID] = m
		case *pglogrepl.BeginMessage:
			current = decoded{}
		case *pglogrepl.InsertMessage:
			current.changes = append(current.changes, row(m.RelationID, m.Tuple))
		case *pglogrepl.UpdateMessage:
			current.changes = append(current.changes, row(m.RelationID, m.NewTuple))
		case *pglogrepl.CommitMessage:
			current.commit = m.CommitLSN
			out = append(out, current)
			for _, c := range current.of("public.commands") {
				last = last || c["idempotency_key"] == lastKey
			}
			if last {
				return out
			}
		default:
			t.Fatalf("unexpected %T in the publication", msg)
		}
	}
}

// P9: the relay role decodes ledger_events through pgoutput. Every committed
// transaction appears once, in commit order, with all its postings and, on
// their rows and those of its hold events, the resulting balances, under
// the parent table names. No row of the mutable balances table appears.
func TestLogicalDecoding(t *testing.T) {
	f := newEnv(t).seed(t)
	conn, err := pgconn.Connect(ctx, ledgertest.DSN(f.db.Name, "ledger_relay")+"&replication=database")
	if err != nil {
		t.Fatalf("connect as ledger_relay: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	// Temporary: the slot ends with the connection. Changes from here on
	// are in it; the commands of the seed are not.
	var before int
	f.inTx(t, f.tenantID, func(tx pgx.Tx) { before = count(t, tx, "commands") })
	const slot = "p9"
	if _, err := pglogrepl.CreateReplicationSlot(ctx, conn, slot, "pgoutput", pglogrepl.CreateReplicationSlotOptions{Temporary: true}); err != nil {
		t.Fatalf("create slot: %v", err)
	}

	// What the stream must show, from the API's responses: per transaction
	// its balances, and the transactions that were sent one after another.
	balances := map[string][]*ledgerv1.Balance{}
	var inOrder []string
	booked := func(transactionID string, b []*ledgerv1.Balance) {
		t.Helper()
		if transactionID == "" {
			t.Fatal("a command that should book was rejected")
		}
		balances[transactionID] = b
	}
	world, a, b := f.account(false), f.account(true), f.account(true)
	funding := f.post(f.debit(world, "1000"), f.credit(a, "1000"))
	booked(funding.TransactionId, funding.Balances)
	inOrder = append(inOrder, funding.TransactionId)

	rejected := f.request(f.debit(b, "1"), f.credit(a, "1"))
	wantReason(t, "overdraw", call(t, f.c.PostTransaction, rejected), "insufficient_funds")

	// Racing transactions, all on a: their order in the stream is the order
	// of a's seq.
	const racers = 8
	requests := make([]*ledgerv1.PostTransactionRequest, racers)
	for i := range requests {
		requests[i] = f.request(f.debit(a, "10"), f.credit(b, "10"))
	}
	responses := make([]*ledgerv1.PostTransactionResponse, racers)
	var wg sync.WaitGroup
	for i := range requests {
		wg.Go(func() { responses[i] = call(t, f.c.PostTransaction, requests[i]) })
	}
	wg.Wait()
	for _, r := range responses {
		booked(r.TransactionId, r.Balances)
	}

	hold := f.hold(a, ledgerv1.HoldKind_HOLD_KIND_AUTHORISATION, "50")
	capture := f.capture(a, hold, "30", ledgerv1.Remainder_REMAINDER_RELEASE, b)
	booked(capture.TransactionId, capture.Balances)
	reversal := call(t, f.c.ReverseTransaction, &ledgerv1.ReverseTransactionRequest{
		Meta: f.meta(), TransactionId: capture.TransactionId, Overdraw: ledgerv1.Overdraw_OVERDRAW_REJECT,
	})
	booked(reversal.TransactionId, reversal.Balances)
	// The next month: rows in other partitions, under the same names.
	f.db.Clock.Advance(31 * 24 * time.Hour)
	lastRequest := f.request(f.debit(a, "5"), f.credit(b, "5"))
	later := call(t, f.c.PostTransaction, lastRequest)
	booked(later.TransactionId, later.Balances)
	inOrder = append(inOrder, capture.TransactionId, reversal.TransactionId, later.TransactionId)

	stream := decodeUntil(t, conn, slot, lastRequest.Meta.IdempotencyKey)

	published := []string{"public.commands", "public.hold_events", "public.postings", "public.transactions"}
	var streamOrder []string
	seen := map[string]bool{}
	keys := map[string]bool{}
	lastSeq := map[string]int64{}
	var lastCommit pglogrepl.LSN
	for i, d := range stream {
		if d.commit <= lastCommit {
			t.Errorf("transaction %d: commit position %s is not after %s", i, d.commit, lastCommit)
		}
		lastCommit = d.commit
		for _, c := range d.changes {
			if !slices.Contains(published, c.relation) {
				t.Errorf("transaction %d: a row of %s, want only the parent tables %v", i, c.relation, published)
			}
		}
		// Each command commits once and writes its commands row last.
		commands := d.of("public.commands")
		if len(commands) != 1 || keys[commands[0]["idempotency_key"]] {
			t.Fatalf("transaction %d: commands rows %v, want one with a key not seen before", i, commands)
		}
		keys[commands[0]["idempotency_key"]] = true
		// A rejection names the account it is about, and nothing else does.
		by, isRejection := "", commands[0]["idempotency_key"] == rejected.Meta.IdempotencyKey
		if isRejection {
			by = b
		}
		if got := commands[0]["account_id"]; got != by {
			t.Errorf("transaction %d: commands.account_id %q, want %q (rejection: %t)", i, got, by, isRejection)
		}

		transactions := d.of("public.transactions")
		if len(transactions) == 0 {
			if n := len(d.of("public.postings")); n != 0 {
				t.Errorf("transaction %d: %d postings without a transactions row", i, n)
			}
			continue
		}
		transactionID := transactions[0]["transaction_id"]
		if len(transactions) != 1 || seen[transactionID] {
			t.Fatalf("transaction %d: transactions rows %v, commands row %v; want one transaction, seen for the first time", i, transactions, commands[0])
		}
		seen[transactionID] = true
		streamOrder = append(streamOrder, transactionID)

		// All its postings, as GetTransaction returns them.
		var got, want []string
		for _, p := range d.of("public.postings") {
			seq, _ := strconv.ParseInt(p["seq"], 10, 64)
			if seq != lastSeq[p["account_id"]]+1 {
				t.Errorf("transaction %s: seq %d of account %s arrives after seq %d", transactionID, seq, p["account_id"], lastSeq[p["account_id"]])
			}
			lastSeq[p["account_id"]] = seq
			got = append(got, fmt.Sprint(p["transaction_id"], p["account_id"], p["entity_id"], p["asset_id"], p["seq"], p["direction"], p["amount"], p["balance_after"], p["business_date"]))
		}
		for _, p := range call(t, f.c.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: transactionID}).Postings {
			direction := "C"
			if p.Direction == ledgerv1.Direction_DIRECTION_DEBIT {
				direction = "D"
			}
			want = append(want, fmt.Sprint(p.TransactionId, p.AccountId, p.EntityId, p.AssetId, p.Seq, direction, p.Amount, p.BalanceAfter, p.BusinessDate))
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("transaction %s: postings in the stream\n got %q\nwant %q", transactionID, got, want)
		}

		// The balances it left, as the command's response states them: per
		// account on the last row that changed it, a hold event after a
		// posting.
		got, want = nil, nil
		left := map[string]string{}
		for _, c := range d.changes {
			r := c.row
			switch c.relation {
			case "public.postings":
				left[r["account_id"]] = fmt.Sprint(r["account_id"], r["balance_after"], r["pending_debit_after"], r["reserved_after"], r["credit_limit_after"], r["seq"])
			case "public.hold_events":
				left[r["account_id"]] = fmt.Sprint(r["account_id"], r["booked_after"], r["pending_debit_after"], r["reserved_after"], r["credit_limit_after"], r["account_seq"])
			}
		}
		for _, b := range left {
			got = append(got, b)
		}
		for _, r := range balances[transactionID] {
			want = append(want, fmt.Sprint(r.AccountId, r.Booked, r.PendingDebit, r.Reserved, r.CreditLimit, r.LastSeq))
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("transaction %s: balances in the stream\n got %q\nwant %q", transactionID, got, want)
		}
	}

	// Every booked transaction, once: none missing, none besides.
	var all []string
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		rows, _ := tx.Query(ctx, "SELECT transaction_id::text FROM transactions")
		if all, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			t.Fatal(err)
		}
		if n := count(t, tx, "commands") - before; n != len(stream) {
			t.Errorf("%d transactions in the stream, %d commands since the slot was created", len(stream), n)
		}
	})
	if len(all) != len(balances) || len(seen) != len(all) {
		t.Fatalf("%d transactions in the database, %d booked by the test, %d in the stream", len(all), len(balances), len(seen))
	}
	for _, transactionID := range all {
		if !seen[transactionID] {
			t.Errorf("transaction %s is not in the stream", transactionID)
		}
	}
	// Commit order: what was sent one after another arrives in that order.
	position := -1
	for _, transactionID := range inOrder {
		next := slices.Index(streamOrder, transactionID)
		if next <= position {
			t.Errorf("transaction %s is at position %d of the stream, after one sent later", transactionID, next)
		}
		position = next
	}
}
