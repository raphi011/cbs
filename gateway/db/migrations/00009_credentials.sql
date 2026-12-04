-- +goose Up

-- Who a machine at the edge is to the Gateway: the subject of the identity
-- provider's token (client-credentials grant), the tenant it acts for and
-- what it may do there. It is read to find the tenant, so it has no
-- row-level security. Rows are written with the owner role; gateway_app can
-- only read them. A revoked row stays: its subject is not given out again.
CREATE TABLE credentials (
    subject    text PRIMARY KEY,
    tenant_id  uuid NOT NULL,
    scopes     text[] NOT NULL CHECK (scopes <@ ARRAY['webhooks:read', 'webhooks:write', 'webhooks:restricted']),
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz
);
GRANT SELECT ON credentials TO gateway_app;
