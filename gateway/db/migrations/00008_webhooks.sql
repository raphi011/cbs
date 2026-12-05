-- +goose Up

-- River's tables are bookkeeping across tenants: no tenant column, no
-- row-level security. A job of one tenant names it in its arguments.
GRANT SELECT, INSERT, UPDATE, DELETE ON river_job, river_leader, river_queue, river_notification TO gateway_app;
GRANT USAGE ON SEQUENCE river_job_id_seq, river_notification_id_seq TO gateway_app;

-- Where a tenant's events are sent to. A restricted endpoint gets the
-- events of the tenant's restricted topic, with the personal fields. Each
-- has an Ed25519 key of its own that signs its deliveries (ch. 6).
CREATE TABLE webhook_endpoints (
    tenant_id   uuid NOT NULL,
    endpoint_id uuid NOT NULL,
    url         text NOT NULL,
    restricted  boolean NOT NULL,
    key_id      text NOT NULL,
    public_key  bytea NOT NULL,
    signing_key bytea NOT NULL, -- the key's seed, wrapped for this endpoint
    status      text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'disabled')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, endpoint_id)
);

-- One event for one endpoint. The events of one stream, an endpoint and a
-- message key, are sent one after another in the order of position. A
-- parked one holds every later one of its stream back until it is replayed.
CREATE TABLE webhook_deliveries (
    tenant_id    uuid NOT NULL,
    endpoint_id  uuid NOT NULL,
    event_id     uuid NOT NULL,
    position     bigint GENERATED ALWAYS AS IDENTITY, -- the order in which the topic was read
    stream_key   text NOT NULL, -- the message key: an account, or a command's idempotency key
    event_type   text NOT NULL,
    event        bytea, -- a serialised cbs.events.v1.Event, until it is delivered
    status       text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'parked', 'delivered')),
    attempts     integer NOT NULL DEFAULT 0, -- failed ones since it was last pending anew
    last_error   text,
    received_at  timestamptz NOT NULL DEFAULT now(),
    delivered_at timestamptz,
    PRIMARY KEY (tenant_id, endpoint_id, event_id),
    FOREIGN KEY (tenant_id, endpoint_id) REFERENCES webhook_endpoints,
    CHECK ((status = 'delivered') = (delivered_at IS NOT NULL)),
    -- A restricted event has personal fields in clear: it is not kept
    -- longer than it is needed.
    CHECK ((status = 'delivered') = (event IS NULL))
);
CREATE INDEX webhook_deliveries_open ON webhook_deliveries (tenant_id, endpoint_id, stream_key, position) WHERE status <> 'delivered';

ALTER TABLE webhook_endpoints ENABLE ROW LEVEL SECURITY;
ALTER TABLE webhook_endpoints FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON webhook_endpoints USING (tenant_id = current_setting('cbs.tenant_id')::uuid);
ALTER TABLE webhook_deliveries ENABLE ROW LEVEL SECURITY;
ALTER TABLE webhook_deliveries FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON webhook_deliveries USING (tenant_id = current_setting('cbs.tenant_id')::uuid);

GRANT SELECT, INSERT, UPDATE ON webhook_endpoints TO gateway_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON webhook_deliveries TO gateway_app;
