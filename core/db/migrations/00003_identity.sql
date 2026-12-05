-- +goose Up

-- Who a signed-in member of staff is to Core: the subject of the identity
-- provider's token, the tenant they work for and their role there. It is
-- read to find the tenant, so like tenants it has no row-level security.
-- Rows are written with the owner role; core_app can only read them.
CREATE TABLE staff_roles (
    subject      text PRIMARY KEY,
    tenant_id    uuid NOT NULL REFERENCES tenants,
    role         text NOT NULL CHECK (role IN ('maker', 'checker')),
    -- They work for every legal entity of the tenant, also one created
    -- later: what a command about the whole tenant needs (ch. 9).
    all_entities boolean NOT NULL
);
GRANT SELECT ON staff_roles TO core_app;

-- The legal entities a member of staff works for, unless all_entities says
-- every one. Read with staff_roles, and like it without row-level security.
CREATE TABLE staff_entities (
    subject   text NOT NULL REFERENCES staff_roles ON DELETE CASCADE,
    entity_id uuid NOT NULL, -- the Ledger's
    PRIMARY KEY (subject, entity_id)
);
GRANT SELECT ON staff_entities TO core_app;

-- One row per query that disclosed an account to a member of staff.
-- Append-only.
CREATE TABLE read_audit (
    tenant_id   uuid NOT NULL,
    read_id     uuid NOT NULL,
    occurred_at timestamptz NOT NULL,
    subject     text NOT NULL,
    operation   text NOT NULL,
    account_id  uuid NOT NULL,
    PRIMARY KEY (tenant_id, read_id)
);
CREATE INDEX read_audit_account ON read_audit (tenant_id, account_id, occurred_at);
ALTER TABLE read_audit ENABLE ROW LEVEL SECURITY;
ALTER TABLE read_audit FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON read_audit USING (tenant_id = current_setting('cbs.tenant_id')::uuid);
GRANT SELECT, INSERT ON read_audit TO core_app;
