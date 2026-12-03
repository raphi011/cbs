// Package outbox holds the events of Core's state changes until the relay
// has published them. An event is appended in the transaction of the change
// it describes, so there is the one if and only if there is the other.
package outbox

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/raphi011/cbs/api/events"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/core/internal/outbox/store"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
)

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
		EventId: eventID.String(), SchemaVersion: events.SchemaVersion, TenantId: tenantID.String(), AggregateId: aggregateID.String(),
		OccurredAt: timestamppb.New(now), CorrelationId: from.CorrelationID, CausationId: from.CausationID,
		Traceparent: events.Traceparent(from.Traceparent), Actor: from.Actor,
	}
	payload(e)
	if e.Type = events.TypeOf(e); e.Type == "" {
		return fmt.Errorf("outbox: an event without a payload of the catalogue")
	}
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
