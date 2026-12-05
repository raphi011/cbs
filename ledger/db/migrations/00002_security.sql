-- +goose Up

-- Row-level security, enabled and forced, on every table except tenants.
-- Forced: the owner is subject to it as well. No role has BYPASSRLS.
-- With no tenant set the policy raises an error instead of matching no row.
-- +goose StatementBegin
DO $$
DECLARE
    t text;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'calendars', 'day_closes', 'assets', 'entities', 'metadata_fields',
        'accounts', 'balances', 'commands', 'idempotency_keys', 'transactions', 'postings',
        'transaction_pii', 'hold_events', 'open_holds', 'chain_roots'
    ] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY tenant_isolation ON %I USING (tenant_id = current_setting(''cbs.tenant_id'')::uuid)', t);
    END LOOP;
END
$$;
-- +goose StatementEnd

-- ledger_app runs the service. Tenants are created with the owner role.
GRANT SELECT ON tenants TO ledger_app;

-- Mutable tables.
GRANT SELECT, INSERT, UPDATE ON calendars, accounts, balances TO ledger_app;
-- An asset changes its status only: amounts are counted in its scale.
GRANT SELECT, INSERT, UPDATE (status) ON assets TO ledger_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON open_holds TO ledger_app;

-- Append-only tables: no UPDATE, DELETE or TRUNCATE. Partitions get no grant
-- of their own, so all access goes through the parent and its policy. Two
-- registry tables are among them: an entity never changes, and the chain's
-- verification relies on the classification of a metadata field.
GRANT SELECT, INSERT ON entities, metadata_fields, day_closes, commands, idempotency_keys, transactions, postings, transaction_pii,
    hold_events, chain_roots TO ledger_app;

-- ledger_redaction deletes personal data and nothing else. The column grant
-- lets it name the row to delete without reading the value.
GRANT DELETE ON transaction_pii TO ledger_redaction;
GRANT SELECT (tenant_id, transaction_id, field) ON transaction_pii TO ledger_redaction;

-- ledger_relay reads the published tables only.
GRANT SELECT ON transactions, postings, hold_events, commands, transaction_pii TO ledger_relay;
