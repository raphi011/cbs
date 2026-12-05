// Package outbox holds the facts of the Gateway's adapters until the relay
// has published them (ch. 4). An event is appended in the transaction that
// changes the adapter's state, so there is the one if and only if there is
// the other.
package outbox

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/raphi011/cbs/api/events"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/gateway/internal/outbox/store"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
)

// Append writes an event about the aggregate, with the next sequence number
// of that aggregate. db is the transaction of the change: the aggregate's
// sequence row stays locked until it ends, so the events of one aggregate
// commit in the order of their numbers. actor is the adapter;
// correlationID what its events and the commands it sends Core share.
func Append(ctx context.Context, db store.DBTX, c clock.Clock, tenantID id.ID, aggregateID, actor, correlationID string, payload func(*eventsv1.Event)) error {
	now := c.Now()
	eventID := id.NewAt(now)
	e := &eventsv1.Event{
		EventId: eventID.String(), SchemaVersion: events.SchemaVersion, TenantId: tenantID.String(), AggregateId: aggregateID,
		OccurredAt: timestamppb.New(now), CorrelationId: correlationID, Actor: actor,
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
