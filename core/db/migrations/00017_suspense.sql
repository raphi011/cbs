-- +goose Up

-- Funds that arrived and could not be applied. Each item is on the suspense
-- account of its reason, asset and entity from 'open' until 'cleared', so
-- that account's balance is the sum of its open and clearing items.
CREATE TABLE suspense_items (
    tenant_id          uuid NOT NULL,
    item_id            uuid NOT NULL,
    reason             text NOT NULL CHECK (reason IN ('unknown_account', 'closed_account', 'screening')),
    asset_id           uuid NOT NULL,
    entity_id          uuid NOT NULL,
    amount             numeric(38, 0) NOT NULL CHECK (amount > 0),
    type_code          text NOT NULL, -- of the transaction that opened it
    -- opening: the Ledger has not answered. failed: it refused. clearing: an
    -- approved clearing waits for the Ledger.
    status             text NOT NULL CHECK (status IN ('opening', 'open', 'clearing', 'cleared', 'failed')),
    -- The payment as the rail gave it. The last three are personal data.
    end_to_end_ref     text NOT NULL,
    answers_ref        text NOT NULL,
    counterparty_name  text NOT NULL,
    reference_text     text NOT NULL,
    identifier         text NOT NULL,
    opened_by          text NOT NULL,
    opened_at          timestamptz NOT NULL,
    opened_tx          uuid, -- the Ledger's transaction
    resolution         text CHECK (resolution IN ('applied', 'returned', 'frozen')),
    applied_account_id uuid,
    cleared_tx         uuid,
    cleared_by         text,
    cleared_at         timestamptz,
    PRIMARY KEY (tenant_id, item_id),
    CHECK ((status IN ('open', 'clearing', 'cleared')) = (opened_tx IS NOT NULL)),
    CHECK ((status IN ('clearing', 'cleared')) = (resolution IS NOT NULL)),
    CHECK ((coalesce(resolution, '') IN ('applied', 'frozen')) = (applied_account_id IS NOT NULL)),
    CHECK ((status = 'cleared') = (cleared_tx IS NOT NULL AND cleared_by IS NOT NULL AND cleared_at IS NOT NULL))
);
CREATE INDEX suspense_items_status ON suspense_items (tenant_id, status, opened_at);

ALTER TABLE suspense_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE suspense_items FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON suspense_items USING (tenant_id = current_setting('cbs.tenant_id')::uuid);

GRANT SELECT, INSERT, UPDATE ON suspense_items TO core_app;
