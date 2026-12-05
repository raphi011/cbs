-- +goose Up

-- The facts only the Gateway's adapters know (ch. 4), each written in the
-- transaction that changes the adapter's state. As Core's outbox: the relay
-- reads it from the write-ahead log through the publication below and never
-- queries the table. Append-only, partitioned by day: old days are dropped
-- whole.
CREATE TABLE outbox (
    tenant_id    uuid NOT NULL,
    occurred_at  timestamptz NOT NULL,
    event_id     uuid NOT NULL,
    event_type   text NOT NULL,
    aggregate_id text NOT NULL, -- the adapter and its reference: no id of Core's
    seq          bigint NOT NULL CHECK (seq > 0), -- per aggregate, without a gap
    event        bytea NOT NULL, -- a serialised cbs.events.v1.Event
    PRIMARY KEY (tenant_id, occurred_at, event_id)
) PARTITION BY RANGE (occurred_at);

-- The last sequence number given to an event of an aggregate. Its row lock
-- puts the events of one aggregate in order.
CREATE TABLE outbox_sequences (
    tenant_id    uuid NOT NULL,
    aggregate_id text NOT NULL,
    last_seq     bigint NOT NULL,
    PRIMARY KEY (tenant_id, aggregate_id)
);

ALTER TABLE outbox ENABLE ROW LEVEL SECURITY;
ALTER TABLE outbox FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON outbox USING (tenant_id = current_setting('cbs.tenant_id')::uuid);
ALTER TABLE outbox_sequences ENABLE ROW LEVEL SECURITY;
ALTER TABLE outbox_sequences FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON outbox_sequences USING (tenant_id = current_setting('cbs.tenant_id')::uuid);

GRANT SELECT, INSERT ON outbox TO gateway_app;
GRANT SELECT, INSERT, UPDATE ON outbox_sequences TO gateway_app;

-- The Gateway's published interface, read by its own relay. Partitions are
-- published under the parent's name.
GRANT SELECT ON outbox TO gateway_relay;
CREATE PUBLICATION gateway_events FOR TABLE outbox
    WITH (publish = 'insert', publish_via_partition_root = true);
