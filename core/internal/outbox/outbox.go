// Package outbox holds the events of Core's state changes until the relay
// has published them. An event is appended in the transaction of the change
// it describes, so there is the one if and only if there is the other.
package outbox

import (
	"context"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/core/internal/outbox/store"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
)

// SchemaVersion is the version of the event contract Core writes.
const SchemaVersion = 1

// types are the catalogue names of the payloads, by their field in the
// envelope's oneof.
var types = map[string]string{
	"account_opened":             "account.opened",
	"account_activated":          "account.activated",
	"account_blocked":            "account.blocked",
	"account_unblocked":          "account.unblocked",
	"account_closure_started":    "account.closure_started",
	"account_closed":             "account.closed",
	"account_party_role_changed": "account.party_role_changed",
	"limit_changed":              "limit.changed",
	"fee_charged":                "fee.charged",
	"fee_waived":                 "fee.waived",
	"business_day_closed":        "business_day.closed",
	"command_intent_stuck":       "command.intent_stuck",
}

// traceparent is the W3C trace context header. A request's header is the
// caller's text: anything else does not reach the public contract.
var traceparent = regexp.MustCompile(`^[0-9a-f]{2}-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$`)

// Origin is the command an event comes from.
type Origin struct {
	Actor         string
	CorrelationID string
	CausationID   string // the command's idempotency key
	Traceparent   string
}

// Append writes an event about the aggregate, with the next sequence number
// of that aggregate. db is the transaction of the change: the aggregate's
// sequence row stays locked until it ends, so the events of one aggregate
// commit in the order of their numbers.
func Append(ctx context.Context, db store.DBTX, c clock.Clock, tenantID, aggregateID id.ID, from Origin, payload func(*eventsv1.Event)) error {
	now := c.Now()
	eventID := id.NewAt(now)
	e := &eventsv1.Event{
		EventId: eventID.String(), SchemaVersion: SchemaVersion, TenantId: tenantID.String(), AggregateId: aggregateID.String(),
		OccurredAt: timestamppb.New(now), CorrelationId: from.CorrelationID, CausationId: from.CausationID,
		Traceparent: from.Traceparent, Actor: from.Actor,
	}
	if !traceparent.MatchString(e.Traceparent) {
		e.Traceparent = ""
	}
	payload(e)
	set := e.ProtoReflect().WhichOneof(e.ProtoReflect().Descriptor().Oneofs().ByName("payload"))
	if set == nil || types[string(set.Name())] == "" {
		return fmt.Errorf("outbox: an event without a payload of the catalogue")
	}
	e.Type = types[string(set.Name())]
	q := store.New(db)
	seq, err := q.NextSeq(ctx, store.NextSeqParams{TenantID: tenantID, AggregateID: aggregateID})
	if err != nil {
		return err
	}
	e.Sequence = seq
	event, err := proto.Marshal(e)
	if err != nil {
		return err
	}
	return q.Insert(ctx, store.InsertParams{
		TenantID: tenantID, OccurredAt: pgtype.Timestamptz{Time: now, Valid: true}, EventID: eventID,
		EventType: e.Type, AggregateID: aggregateID, Seq: seq, Event: event,
	})
}
