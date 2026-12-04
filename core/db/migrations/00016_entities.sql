-- +goose Up

-- The legal entities of the tenant as Core knows them. The registry is the
-- Ledger's. An entity is being created until the Ledger has it and its
-- internal accounts are open. The bank code and the digits are those of its
-- number range, which starts when the Ledger has answered with the id.
CREATE TABLE entities (
    tenant_id           uuid NOT NULL,
    code                text NOT NULL,
    entity_id           uuid, -- the Ledger's; absent until it answered
    name                text NOT NULL,
    country             text NOT NULL CHECK (country ~ '^[A-Z]{2}$'),
    functional_currency text NOT NULL, -- an asset code: the currency of the entity's GL feed
    bank_code           text NOT NULL CHECK (bank_code ~ '^[0-9A-Z]{1,12}$'),
    account_digits      integer NOT NULL CHECK (account_digits BETWEEN 1 AND 18),
    status              text NOT NULL CHECK (status IN ('creating', 'active')),
    PRIMARY KEY (tenant_id, code),
    UNIQUE (tenant_id, entity_id),
    UNIQUE (tenant_id, country, bank_code), -- two entities with one bank code would issue the same IBANs
    CHECK (status = 'creating' OR entity_id IS NOT NULL)
);

ALTER TABLE entities ENABLE ROW LEVEL SECURITY;
ALTER TABLE entities FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON entities USING (tenant_id = current_setting('cbs.tenant_id')::uuid);
GRANT SELECT, INSERT, UPDATE ON entities TO core_app;
