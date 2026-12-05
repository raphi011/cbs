-- +goose Up

-- The fraud scorer's own state, built from the tenant's restricted topic:
-- a pre-commit hook may not read Core's or the Ledger's database, and has
-- no time to ask them.

-- Which Ledger account is which account of Core, from account.opened: the
-- hook is asked with Core's id, the Ledger's events carry the Ledger's.
CREATE TABLE fraud_accounts (
    tenant_id         uuid NOT NULL,
    account_id        uuid NOT NULL,
    ledger_account_id uuid NOT NULL,
    PRIMARY KEY (tenant_id, account_id)
);

-- Every posting of transaction.posted, by the account's own seq, so an
-- event read twice finds its row. Of every Ledger account: the event of a
-- posting may come before the account.opened that says whose it is.
-- shortcut: never pruned, and the internal accounts' postings are kept
-- too; a retention job when the table shows in the database's size.
CREATE TABLE fraud_postings (
    tenant_id         uuid NOT NULL,
    ledger_account_id uuid NOT NULL,
    seq               bigint NOT NULL,
    direction         text NOT NULL CHECK (direction IN ('debit', 'credit')),
    amount            numeric(38, 0) NOT NULL CHECK (amount > 0),
    -- SHA-256 of the counterparty's name, or empty: the rules ask only
    -- whether two names are the same.
    counterparty      text NOT NULL,
    booked_at         timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, ledger_account_id, seq)
);

-- What the scorer answered, by Core's decision key: asked again, it answers
-- the same, though the postings have moved on since.
CREATE TABLE fraud_decisions (
    tenant_id    uuid NOT NULL,
    decision_key text NOT NULL,
    account_id   uuid NOT NULL,
    score        integer NOT NULL,
    reasons      text NOT NULL, -- the rules that fired, comma-separated
    vetoed       boolean NOT NULL, -- the answer; false in shadow mode whatever the score
    reference    text NOT NULL,
    decided_at   timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, decision_key)
);

ALTER TABLE fraud_accounts ENABLE ROW LEVEL SECURITY;
ALTER TABLE fraud_accounts FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON fraud_accounts USING (tenant_id = current_setting('cbs.tenant_id')::uuid);
ALTER TABLE fraud_postings ENABLE ROW LEVEL SECURITY;
ALTER TABLE fraud_postings FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON fraud_postings USING (tenant_id = current_setting('cbs.tenant_id')::uuid);
ALTER TABLE fraud_decisions ENABLE ROW LEVEL SECURITY;
ALTER TABLE fraud_decisions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON fraud_decisions USING (tenant_id = current_setting('cbs.tenant_id')::uuid);

GRANT SELECT, INSERT ON fraud_accounts, fraud_postings, fraud_decisions TO gateway_app;
