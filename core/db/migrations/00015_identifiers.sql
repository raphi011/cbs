-- +goose Up

-- The numbers a legal entity issues as IBANs: the country and bank code of
-- its licence, and a counter for the account part. The counter only rises,
-- so a number is issued once. Its row lock puts the issuers in a queue.
CREATE TABLE number_ranges (
    tenant_id      uuid NOT NULL,
    entity_id      uuid NOT NULL, -- the Ledger's
    country        text NOT NULL CHECK (country ~ '^[A-Z]{2}$'),
    bank_code      text NOT NULL CHECK (bank_code ~ '^[0-9A-Z]{1,12}$'),
    account_digits integer NOT NULL CHECK (account_digits BETWEEN 1 AND 18), -- of the account part, zero-padded
    next_number    bigint NOT NULL DEFAULT 1 CHECK (next_number > 0),
    PRIMARY KEY (tenant_id, entity_id),
    CHECK (length(bank_code) + account_digits <= 30) -- an IBAN has 34 characters at most
);

-- What the outside world names an account by. Type and value point to one
-- account; an account may have many. A row is never deleted, so a value is
-- never given out twice.
CREATE TABLE identifiers (
    tenant_id  uuid NOT NULL,
    type       text NOT NULL CHECK (type IN ('iban', 'legacy')),
    value      text NOT NULL CHECK (length(value) BETWEEN 1 AND 64),
    account_id uuid, -- absent: of an opening that waits, or waited, for its checker
    status     text NOT NULL CHECK (status IN ('reserved', 'active', 'retired')),
    PRIMARY KEY (tenant_id, type, value),
    FOREIGN KEY (tenant_id, account_id) REFERENCES accounts,
    CHECK (account_id IS NOT NULL OR status <> 'active')
);
CREATE INDEX identifiers_account ON identifiers (tenant_id, account_id);

-- Each row is the identifier after a change: what it pointed to from
-- changed_at on. Append-only.
CREATE TABLE identifier_history (
    tenant_id       uuid NOT NULL,
    type            text NOT NULL,
    value           text NOT NULL,
    seq             integer NOT NULL CHECK (seq > 0),
    account_id      uuid,
    status          text NOT NULL,
    actor           text NOT NULL,
    idempotency_key text NOT NULL, -- the command that caused the change
    changed_at      timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, type, value, seq),
    FOREIGN KEY (tenant_id, type, value) REFERENCES identifiers
);

-- The assets of the tenant as Core knows them from its own commands. The
-- registry is the Ledger's; this says whether a code is taken, what status
-- the Ledger last accepted, and the scale, which never changes (C159).
CREATE TABLE assets (
    tenant_id uuid NOT NULL,
    code      text NOT NULL,
    asset_id  uuid, -- the Ledger's; absent until it answered
    scale     integer NOT NULL CHECK (scale BETWEEN 0 AND 38),
    status    text NOT NULL CHECK (status IN ('adding', 'active', 'delisted')),
    PRIMARY KEY (tenant_id, code),
    UNIQUE (tenant_id, asset_id),
    CHECK ((status = 'adding') = (asset_id IS NULL))
);

-- +goose StatementBegin
DO $$
DECLARE
    t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['number_ranges', 'identifiers', 'identifier_history', 'assets'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY tenant_isolation ON %I USING (tenant_id = current_setting(''cbs.tenant_id'')::uuid)', t);
    END LOOP;
END
$$;
-- +goose StatementEnd

GRANT SELECT, INSERT, UPDATE ON number_ranges, identifiers TO core_app;
GRANT SELECT, INSERT, UPDATE (asset_id, status) ON assets TO core_app;
GRANT SELECT, INSERT ON identifier_history TO core_app;
