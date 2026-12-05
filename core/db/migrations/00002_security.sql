-- +goose Up

-- Row-level security, enabled and forced, on every table except tenants.
-- With no tenant set the policy raises an error instead of matching no row.
-- +goose StatementBegin
DO $$
DECLARE
    t text;
BEGIN
    FOREACH t IN ARRAY ARRAY[
        'products', 'product_versions', 'accounts', 'account_ledger_accounts',
        'account_state_history', 'internal_account_codes', 'internal_accounts', 'posting_rule_legs', 'intents', 'command_log', 'idempotency_keys'
    ] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY tenant_isolation ON %I USING (tenant_id = current_setting(''cbs.tenant_id'')::uuid)', t);
    END LOOP;
END
$$;
-- +goose StatementEnd

-- core_app runs the service. Tenants are created with the owner role.
GRANT SELECT ON tenants TO core_app;

-- Mutable tables.
GRANT SELECT, INSERT, UPDATE ON products, accounts, account_ledger_accounts, internal_accounts, posting_rule_legs, intents
    TO core_app;

-- Append-only tables: no UPDATE, DELETE or TRUNCATE.
GRANT SELECT, INSERT ON product_versions, account_state_history, command_log, idempotency_keys, internal_account_codes TO core_app;
