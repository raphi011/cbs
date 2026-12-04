package relay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/raphi011/cbs/api/events"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/platform/fieldcrypt"
	"github.com/raphi011/cbs/platform/id"
)

// ledger turns the rows one Ledger transaction left in the published tables
// into the Ledger's events. The same rows give the same events, ids
// included, so a transaction that is read twice is published as duplicates.
type ledger struct {
	keys fieldcrypt.KeyProvider
}

// rejected are the commands whose rejection is a transaction.rejected.
var rejected = map[string]bool{
	"PostTransaction": true, "ReverseTransaction": true, "CaptureHold": true,
	"CreateHold": true, "AdjustHold": true, "ReleaseHold": true,
}

func (l ledger) events(ctx context.Context, rows []row) ([]message, error) {
	var out []message
	var transaction map[string]string
	var postings, pii []map[string]string
	var accounts []string // posted to, in the order of the postings
	balances := map[string]*eventsv1.Balance{}
	for _, r := range rows {
		switch r.table {
		case "transactions":
			if transaction != nil {
				return nil, errors.New("two transactions rows in one database transaction")
			}
			transaction = r.cols
		case "postings":
			postings = append(postings, r.cols)
		case "transaction_pii":
			pii = append(pii, r.cols)
		case "balances":
			b, err := balance(r.cols)
			if err != nil {
				return nil, err
			}
			balances[b.AccountId] = b // the last one is the row as committed
		}
	}

	if transaction != nil {
		t := &eventsv1.Transaction{
			TransactionId: transaction["transaction_id"], TypeCode: transaction["type_code"],
			ReversesTransactionId: transaction["reverses_transaction_id"], HoldId: transaction["hold_id"],
		}
		at, err := timestamp(transaction["booked_at"])
		if err != nil {
			return nil, err
		}
		t.BookedAt = timestamppb.New(at)
		for _, p := range postings {
			seq, err := strconv.ParseInt(p["seq"], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("postings.seq: %w", err)
			}
			direction := "credit"
			if p["direction"] == "D" {
				direction = "debit"
			}
			account := p["account_id"]
			t.Postings = append(t.Postings, &eventsv1.Posting{
				AccountId: account, Seq: seq, EntityId: p["entity_id"], AssetId: p["asset_id"], Direction: direction,
				Amount: p["amount"], BusinessDate: p["business_date"], ValueDate: p["value_date"], BalanceAfter: p["balance_after"],
			})
			if balances[account] == nil {
				return nil, fmt.Errorf("a posting to account %s without its balances row", account)
			}
			// The balances row has no asset: an account has one, its postings name it.
			balances[account].AssetId = p["asset_id"]
			if !slices.Contains(accounts, account) {
				accounts = append(accounts, account)
				t.Balances = append(t.Balances, balances[account])
			}
		}
		var stored map[string]struct{ Value string }
		if err := json.Unmarshal([]byte(transaction["metadata"]), &stored); err != nil {
			return nil, fmt.Errorf("transactions.metadata: %w", err)
		}
		for field, f := range stored {
			if t.Metadata == nil {
				t.Metadata = map[string]string{}
			}
			t.Metadata[field] = f.Value
		}
		personal, err := l.personal(ctx, pii)
		if err != nil {
			return nil, err
		}
		for _, account := range accounts {
			envelope := func(eventType string, payload func(*eventsv1.Event)) *eventsv1.Event {
				e := origin(transaction, at, eventType, t.TransactionId, account)
				e.AggregateId, e.Sequence = account, balances[account].LastSeq
				payload(e)
				return e
			}
			posted := envelope("transaction.posted", func(e *eventsv1.Event) {
				e.Payload = &eventsv1.Event_TransactionPosted{TransactionPosted: &eventsv1.TransactionPosted{AccountId: account, Transaction: t}}
			})
			m := message{tenantID: posted.TenantId, key: account, event: marshal(posted)}
			if len(personal) > 0 {
				withPersonal := proto.Clone(posted).(*eventsv1.Event)
				withPersonal.GetTransactionPosted().Transaction.PersonalMetadata = personal
				m.restricted = marshal(withPersonal)
			}
			out = append(out, m)
			if t.ReversesTransactionId != "" {
				out = append(out, message{tenantID: posted.TenantId, key: account, event: marshal(envelope("transaction.reversed", func(e *eventsv1.Event) {
					e.Payload = &eventsv1.Event_TransactionReversed{TransactionReversed: &eventsv1.TransactionReversed{
						AccountId: account, TransactionId: t.ReversesTransactionId, ReversalTransactionId: t.TransactionId,
					}}
				}))})
			}
			out = append(out, message{tenantID: posted.TenantId, key: account, event: marshal(envelope("balance.changed", func(e *eventsv1.Event) {
				e.Payload = &eventsv1.Event_BalanceChanged{BalanceChanged: &eventsv1.BalanceChanged{
					AccountId: account, TransactionId: t.TransactionId, Balance: balances[account],
				}}
			}))})
		}
	}

	for _, r := range rows {
		switch {
		case r.table == "hold_events":
			e, err := holdEvent(r.cols, balances)
			if err != nil {
				return nil, err
			}
			out = append(out, message{tenantID: e.TenantId, key: r.cols["account_id"], event: marshal(e)})
		case r.table == "commands" && r.cols["outcome"] == "rejected" && rejected[r.cols["command_type"]]:
			at, err := timestamp(r.cols["received_at"])
			if err != nil {
				return nil, err
			}
			account := r.cols["account_id"]
			e := origin(r.cols, at, "transaction.rejected", r.cols["idempotency_key"])
			e.AggregateId = account
			e.Payload = &eventsv1.Event_TransactionRejected{TransactionRejected: &eventsv1.TransactionRejected{
				AccountId: account, CommandType: r.cols["command_type"], Reason: r.cols["rejection_reason"],
			}}
			// A rejection about no account has no stream to be ordered in.
			key := account
			if key == "" {
				key = r.cols["idempotency_key"]
			}
			out = append(out, message{tenantID: e.TenantId, key: key, event: marshal(e)})
		}
	}
	for _, m := range out {
		if m.tenantID == "" || m.key == "" {
			return nil, errors.New("an event without a tenant or a key")
		}
	}
	return out, nil
}

// personal decrypts the personal fields of the transaction, in the form the
// Ledger seals them and with its keys. A field that does not open is an
// error, which ends the relay at this transaction.
func (l ledger) personal(ctx context.Context, pii []map[string]string) (map[string]string, error) {
	fields := map[string]string{}
	for _, p := range pii {
		tenantID, err := id.Parse(p["tenant_id"])
		if err != nil {
			return nil, err
		}
		transactionID, err := id.Parse(p["transaction_id"])
		if err != nil {
			return nil, err
		}
		ciphertext, err := bytea(p["ciphertext"])
		if err != nil {
			return nil, err
		}
		_, value, err := fieldcrypt.OpenField(ctx, l.keys, p["key_id"], ciphertext, tenantID, transactionID, p["field"])
		if err != nil {
			return nil, fmt.Errorf("personal field %s of transaction %s: %w", p["field"], transactionID, err)
		}
		fields[p["field"]] = value
	}
	return fields, nil
}

func holdEvent(h map[string]string, balances map[string]*eventsv1.Balance) (*eventsv1.Event, error) {
	at, err := timestamp(h["occurred_at"])
	if err != nil {
		return nil, err
	}
	seq, err := strconv.ParseInt(h["event_seq"], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("hold_events.event_seq: %w", err)
	}
	hold := &eventsv1.Hold{
		HoldId: h["hold_id"], AccountId: h["account_id"], EntityId: h["entity_id"], AssetId: h["asset_id"],
		Kind: h["hold_kind"], Amount: h["amount_after"], Reason: h["reason"], ExternalRef: h["external_ref"],
	}
	if expires, ok := h["expires_at"]; ok {
		t, err := timestamp(expires)
		if err != nil {
			return nil, err
		}
		hold.ExpiresAt = timestamppb.New(t)
	}
	if rank, ok := h["rank"]; ok {
		n, err := strconv.ParseInt(rank, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("hold_events.rank: %w", err)
		}
		hold.Rank = new(int32(n))
	}
	// The account's balance as the database transaction left it.
	b := balances[hold.AccountId]
	if b != nil {
		b.AssetId = hold.AssetId
	}
	e := origin(h, at, "hold."+h["event"], hold.HoldId, h["event_seq"])
	e.AggregateId, e.Sequence = hold.HoldId, seq
	switch h["event"] {
	case "created":
		e.Payload = &eventsv1.Event_HoldCreated{HoldCreated: &eventsv1.HoldCreated{Hold: hold, Balance: b}}
	case "adjusted":
		e.Payload = &eventsv1.Event_HoldAdjusted{HoldAdjusted: &eventsv1.HoldAdjusted{Hold: hold, Balance: b}}
	case "captured":
		e.Payload = &eventsv1.Event_HoldCaptured{HoldCaptured: &eventsv1.HoldCaptured{Hold: hold, Balance: b, TransactionId: h["transaction_id"]}}
	case "released":
		e.Payload = &eventsv1.Event_HoldReleased{HoldReleased: &eventsv1.HoldReleased{Hold: hold, Balance: b}}
	case "expired":
		e.Payload = &eventsv1.Event_HoldExpired{HoldExpired: &eventsv1.HoldExpired{Hold: hold, Balance: b}}
	}
	if events.TypeOf(e) != e.Type {
		return nil, fmt.Errorf("hold_events.event %q is not in the catalogue", h["event"])
	}
	return e, nil
}

// origin starts the envelope of an event from the row that records who did
// what: a transactions, hold_events or commands row. The event id is a
// UUIDv7 of the time whose other bits are a hash of the type and what, so
// the same row gives the same id whenever it is read.
func origin(r map[string]string, at time.Time, eventType string, what ...string) *eventsv1.Event {
	eventID := id.NewAt(at)
	sum := sha256.Sum256([]byte(eventType + "\x00" + r["tenant_id"] + "\x00" + strings.Join(what, "\x00")))
	copy(eventID[6:], sum[:])
	eventID[6] = 0x70 | eventID[6]&0x0f
	eventID[8] = 0x80 | eventID[8]&0x3f
	return &eventsv1.Event{
		EventId: eventID.String(), Type: eventType, SchemaVersion: events.SchemaVersion, TenantId: r["tenant_id"],
		OccurredAt: timestamppb.New(at), CorrelationId: r["correlation_id"], CausationId: r["causation_id"],
		Traceparent: events.Traceparent(r["traceparent"]), Actor: r["actor"],
	}
}

func balance(r map[string]string) (*eventsv1.Balance, error) {
	lastSeq, err := strconv.ParseInt(r["last_seq"], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("balances.last_seq: %w", err)
	}
	available := new(big.Int)
	for i, col := range []string{"booked", "pending_debit", "reserved", "credit_limit"} {
		n, ok := new(big.Int).SetString(r[col], 10)
		if !ok {
			return nil, fmt.Errorf("balances.%s is not an integer", col)
		}
		if i == 1 || i == 2 {
			n.Neg(n)
		}
		available.Add(available, n)
	}
	return &eventsv1.Balance{
		AccountId: r["account_id"], Booked: r["booked"], PendingDebit: r["pending_debit"], Reserved: r["reserved"],
		CreditLimit: r["credit_limit"], Available: available.String(), LastSeq: lastSeq,
	}, nil
}

// timestamp reads a timestamptz column as the session set up in run prints it.
func timestamp(s string) (time.Time, error) {
	t, err := time.Parse("2006-01-02 15:04:05.999999-07", s)
	if err != nil {
		return t, fmt.Errorf("a timestamp column: %w", err)
	}
	return t, nil
}
