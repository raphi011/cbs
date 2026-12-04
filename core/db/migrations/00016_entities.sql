-- +goose Up

-- The legal entities of the tenant as Core knows them. The registry is the
-- Ledger's. An entity is being created until the Ledger has it and its
-- internal accounts are open. The bank code and the digits are those of its
-- number range, which starts when the Ledger has answered with the id. One
-- from before this table has no name and no functional currency.
CREATE TABLE entities (
    tenant_id           uuid NOT NULL,
    code                text NOT NULL,
    entity_id           uuid, -- the Ledger's; absent until it answered
    name                text,
    country             text CHECK (country ~ '^[A-Z]{2}$'),
    functional_currency text, -- an asset code: the currency of the entity's GL feed
    bank_code           text CHECK (bank_code ~ '^[0-9A-Z]{1,12}$'),
    account_digits      integer CHECK (account_digits BETWEEN 1 AND 18),
    status              text NOT NULL CHECK (status IN ('creating', 'active')),
    PRIMARY KEY (tenant_id, code),
    UNIQUE (tenant_id, entity_id),
    UNIQUE (tenant_id, country, bank_code), -- two entities with one bank code would issue the same IBANs
    CHECK (status = 'creating' OR entity_id IS NOT NULL)
);

-- A product belongs to one entity, and so do its versions. Until now the
-- bootstrap alone made entities, one per tenant, with the code MAIN; a
-- tenant with two fails here on the key. The owner reads across tenants,
-- which the forced policies would hide.
ALTER TABLE products NO FORCE ROW LEVEL SECURITY;
ALTER TABLE product_versions NO FORCE ROW LEVEL SECURITY;
ALTER TABLE number_ranges NO FORCE ROW LEVEL SECURITY;
INSERT INTO entities (tenant_id, code, entity_id, country, bank_code, account_digits, status)
SELECT v.tenant_id, 'MAIN', v.entity_id, r.country, r.bank_code, r.account_digits, 'active'
FROM (SELECT DISTINCT tenant_id, entity_id FROM product_versions) v
LEFT JOIN number_ranges r USING (tenant_id, entity_id);
ALTER TABLE products ADD COLUMN entity_id uuid;
UPDATE products p
SET entity_id = (SELECT v.entity_id FROM product_versions v
                 WHERE v.tenant_id = p.tenant_id AND v.product_id = p.product_id AND v.version = 1);
ALTER TABLE products
    ALTER COLUMN entity_id SET NOT NULL,
    DROP CONSTRAINT products_tenant_id_code_key,
    ADD UNIQUE (tenant_id, entity_id, code);
ALTER TABLE product_versions DROP COLUMN entity_id;
ALTER TABLE number_ranges FORCE ROW LEVEL SECURITY;
ALTER TABLE product_versions FORCE ROW LEVEL SECURITY;
ALTER TABLE products FORCE ROW LEVEL SECURITY;

ALTER TABLE entities ENABLE ROW LEVEL SECURITY;
ALTER TABLE entities FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON entities USING (tenant_id = current_setting('cbs.tenant_id')::uuid);
GRANT SELECT, INSERT, UPDATE ON entities TO core_app;
