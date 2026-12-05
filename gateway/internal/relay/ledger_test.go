package relay

import (
	"context"
	"testing"

	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
)

// An event of the Ledger carries the entity of the account whose stream it
// is in: a transaction over two entities gives each account's events that
// account's entity (ch. 9). A rejection has the entity of its commands row.
func TestLedgerEventEntity(t *testing.T) {
	posting := func(account, entity, direction string) row {
		return row{"postings", map[string]string{
			"tenant_id": "t", "account_id": account, "seq": "1", "transaction_id": "tx", "entity_id": entity, "asset_id": "eur",
			"direction": direction, "amount": "5", "business_date": "2026-01-15", "value_date": "2026-01-15", "balance_after": "5",
			"pending_debit_after": "0", "reserved_after": "0", "pending_credit_after": "0", "credit_limit_after": "0",
		}}
	}
	command := func(key, account, entity string) row {
		return row{"commands", map[string]string{
			"tenant_id": "t", "idempotency_key": key, "command_type": "PostTransaction", "outcome": "rejected",
			"rejection_reason": "r", "account_id": account, "entity_id": entity, "received_at": "2026-01-15 10:00:00+00",
		}}
	}
	messages, err := ledger{}.events(context.Background(), []row{
		{"transactions", map[string]string{"tenant_id": "t", "transaction_id": "tx", "type_code": "X", "booked_at": "2026-01-15 10:00:00+00", "metadata": "{}"}},
		posting("a", "entity-a", "D"),
		posting("b", "entity-b", "C"),
		{"hold_events", map[string]string{
			"tenant_id": "t", "hold_id": "h", "event_seq": "1", "event": "created", "account_id": "b", "entity_id": "entity-b", "asset_id": "eur",
			"hold_kind": "authorisation", "amount_after": "1", "account_seq": "1", "booked_after": "5", "pending_debit_after": "1",
			"reserved_after": "0", "pending_credit_after": "0", "credit_limit_after": "0", "occurred_at": "2026-01-15 10:00:00+00",
		}},
		command("k1", "a", "entity-a"),
		command("k2", "", ""),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"transaction.posted a": "entity-a", "balance.changed a": "entity-a",
		"transaction.posted b": "entity-b", "balance.changed b": "entity-b",
		"hold.created h": "entity-b", "transaction.rejected a": "entity-a", "transaction.rejected ": "",
	}
	for _, m := range messages {
		ev := &eventsv1.Event{}
		if err := proto.Unmarshal(m.event, ev); err != nil {
			t.Fatal(err)
		}
		k := ev.Type + " " + ev.AggregateId
		entity, ok := want[k]
		if !ok || ev.EntityId != entity {
			t.Errorf("%s: entity %q, want %q (expected: %v)", k, ev.EntityId, entity, ok)
		}
		delete(want, k)
	}
	if len(want) != 0 {
		t.Errorf("no event for %v", want)
	}
}
