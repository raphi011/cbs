-- +goose Up

-- Every table except tenants starts with tenant_id, and every key and index
-- leads with it. Core stores no balance: it reads them from the Ledger.

CREATE TABLE tenants (
    tenant_id uuid PRIMARY KEY, -- the Ledger's id of the same tenant
    status    text NOT NULL CHECK (status IN ('active', 'suspended'))
);

-- A product belongs to one legal entity, and so do its versions.
CREATE TABLE products (
    tenant_id  uuid NOT NULL,
    product_id uuid NOT NULL,
    entity_id  uuid NOT NULL, -- the Ledger's
    code       text NOT NULL,
    kind       text NOT NULL CHECK (kind IN ('current_account')),
    PRIMARY KEY (tenant_id, product_id),
    UNIQUE (tenant_id, entity_id, code)
);

-- A version is written once. An account pins the version it was opened with.
CREATE TABLE product_versions (
    tenant_id  uuid NOT NULL,
    product_id uuid NOT NULL,
    version    integer NOT NULL CHECK (version > 0),
    asset_id   uuid NOT NULL, -- the Ledger's
    -- The kinds of party that may own an account of this version.
    owner_kinds text[] NOT NULL CHECK (owner_kinds <> '{}' AND owner_kinds <@ ARRAY['natural', 'legal']),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, product_id, version),
    FOREIGN KEY (tenant_id, product_id) REFERENCES products
);

CREATE TABLE accounts (
    tenant_id       uuid NOT NULL,
    account_id      uuid NOT NULL,
    product_id      uuid NOT NULL,
    product_version integer NOT NULL,
    status          text NOT NULL CHECK (status IN ('opening', 'pending', 'active', 'closing', 'closed')),
    opened_at       timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, account_id),
    FOREIGN KEY (tenant_id, product_id, product_version) REFERENCES product_versions
);

-- One contract, N ledger accounts (D14). A current account has one: main.
CREATE TABLE account_ledger_accounts (
    tenant_id         uuid NOT NULL,
    account_id        uuid NOT NULL,
    role              text NOT NULL,
    ledger_account_id uuid NOT NULL,
    asset_id          uuid NOT NULL,
    entity_id         uuid NOT NULL,
    PRIMARY KEY (tenant_id, account_id, role),
    UNIQUE (tenant_id, ledger_account_id),
    FOREIGN KEY (tenant_id, account_id) REFERENCES accounts
);

CREATE TABLE account_state_history (
    tenant_id       uuid NOT NULL,
    account_id      uuid NOT NULL,
    seq             integer NOT NULL CHECK (seq > 0),
    status          text NOT NULL,
    actor           text NOT NULL,
    idempotency_key text NOT NULL, -- the command that caused the change
    changed_at      timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, account_id, seq),
    FOREIGN KEY (tenant_id, account_id) REFERENCES accounts
);

-- What an internal account is for, and the side its balance is expected on:
-- D for what the bank holds or is owed (cash, a nostro mirror), C for what it
-- owes or has earned (suspense, income). The Ledger account of a code is
-- opened with it.
CREATE TABLE internal_account_codes (
    tenant_id   uuid NOT NULL,
    code        text NOT NULL,
    normal_side text NOT NULL CHECK (normal_side IN ('D', 'C')),
    PRIMARY KEY (tenant_id, code)
);

-- The tenant's own ledger accounts: one per code, asset and entity.
CREATE TABLE internal_accounts (
    tenant_id         uuid NOT NULL,
    code              text NOT NULL,
    asset_id          uuid NOT NULL,
    entity_id         uuid NOT NULL,
    ledger_account_id uuid NOT NULL,
    PRIMARY KEY (tenant_id, code, asset_id, entity_id),
    UNIQUE (tenant_id, ledger_account_id),
    FOREIGN KEY (tenant_id, code) REFERENCES internal_account_codes
);

-- A type code names the legs of its transaction: at most one on the
-- customer's account, the others on internal accounts by code, found for the
-- asset and entity of the posting. Every leg has the command's amount, so a
-- rule has as many debits as credits.
CREATE TABLE posting_rule_legs (
    tenant_id             uuid NOT NULL,
    type_code             text NOT NULL,
    leg                   int  NOT NULL CHECK (leg >= 1),
    direction             text NOT NULL CHECK (direction IN ('D', 'C')),
    internal_account_code text, -- NULL: the customer's account
    gl_code               text NOT NULL,
    PRIMARY KEY (tenant_id, type_code, leg),
    FOREIGN KEY (tenant_id, internal_account_code) REFERENCES internal_account_codes
);
CREATE UNIQUE INDEX posting_rule_legs_customer ON posting_rule_legs (tenant_id, type_code)
    WHERE internal_account_code IS NULL;

-- Written before the Ledger is called, completed after it answered. The
-- Ledger call carries the key 'core:' || intent_id, so repeating it is safe.
CREATE TABLE intents (
    tenant_id       uuid NOT NULL,
    intent_id       uuid NOT NULL,
    idempotency_key text NOT NULL, -- of Core's command
    command_type    text NOT NULL,
    executes        text NOT NULL, -- the command type, or for Approve the type of the approved command
    request_hash    bytea NOT NULL,
    account_id      uuid, -- the account the command is on or creates
    ledger_request  bytea NOT NULL, -- the serialised Ledger request
    status          text NOT NULL CHECK (status IN ('pending', 'done')),
    actor           text NOT NULL,
    correlation_id  text,
    traceparent     text,
    issued_at       timestamptz NOT NULL, -- of Core's command
    created_at      timestamptz NOT NULL,
    completed_at    timestamptz,
    PRIMARY KEY (tenant_id, intent_id),
    CHECK ((status = 'done') = (completed_at IS NOT NULL))
);

CREATE INDEX intents_pending ON intents (tenant_id, created_at) WHERE status = 'pending';

-- One complete row per command, accepted or rejected, written with its
-- outcome, and kept: a key may come again once idempotency_keys has
-- dropped it.
CREATE TABLE command_log (
    tenant_id        uuid NOT NULL,
    command_id       uuid NOT NULL, -- the intent's id, if the command has one
    idempotency_key  text NOT NULL,
    command_type     text NOT NULL,
    request_hash     bytea NOT NULL,
    outcome          text NOT NULL CHECK (outcome IN ('accepted', 'rejected')),
    rejection_reason text,
    response         bytea NOT NULL,
    account_id       uuid,
    intent_id        uuid, -- absent: rejected before any Ledger call
    actor            text NOT NULL,
    correlation_id   text,
    traceparent      text,
    issued_at        timestamptz NOT NULL,
    received_at      timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, command_id),
    CHECK ((outcome = 'rejected') = (rejection_reason IS NOT NULL))
);

CREATE INDEX command_log_key ON command_log (tenant_id, idempotency_key, received_at);

-- The idempotency store (ch. 10): which command a key answers with, the
-- row of command_log or, until it has an outcome, the intent. One partition
-- per day of receipt; core maintain drops a day once it is older than the
-- idempotency window and its margin.
CREATE TABLE idempotency_keys (
    tenant_id       uuid NOT NULL,
    idempotency_key text NOT NULL,
    received_at     timestamptz NOT NULL,
    command_id      uuid NOT NULL,
    PRIMARY KEY (tenant_id, idempotency_key, received_at)
) PARTITION BY RANGE (received_at);
