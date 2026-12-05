-- +goose Up

-- Amounts are numeric(38,0) in the asset's smallest unit. Every table except
-- tenants starts with tenant_id, and every key and index leads with it.

CREATE TABLE tenants (
    tenant_id uuid PRIMARY KEY,
    status    text NOT NULL CHECK (status IN ('active', 'suspended'))
);

CREATE TABLE calendars (
    tenant_id             uuid NOT NULL,
    calendar_id           uuid NOT NULL,
    current_business_date date NOT NULL,
    PRIMARY KEY (tenant_id, calendar_id)
);

CREATE TABLE day_closes (
    tenant_id          uuid NOT NULL,
    calendar_id        uuid NOT NULL,
    business_date      date NOT NULL,
    next_business_date date NOT NULL,
    closed_at          timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, calendar_id, business_date),
    FOREIGN KEY (tenant_id, calendar_id) REFERENCES calendars,
    CHECK (next_business_date > business_date)
);

CREATE TABLE assets (
    tenant_id   uuid NOT NULL,
    asset_id    uuid NOT NULL,
    code        text NOT NULL,
    class       text NOT NULL CHECK (class IN ('fiat', 'crypto', 'security', 'points')),
    scale       integer NOT NULL CHECK (scale BETWEEN 0 AND 38),
    calendar_id uuid NOT NULL,
    status      text NOT NULL CHECK (status IN ('active', 'delisted')),
    PRIMARY KEY (tenant_id, asset_id),
    UNIQUE (tenant_id, code),
    FOREIGN KEY (tenant_id, calendar_id) REFERENCES calendars
);

CREATE TABLE entities (
    tenant_id uuid NOT NULL,
    entity_id uuid NOT NULL,
    code      text NOT NULL,
    PRIMARY KEY (tenant_id, entity_id),
    UNIQUE (tenant_id, code)
);

CREATE TABLE metadata_fields (
    tenant_id      uuid NOT NULL,
    field          text NOT NULL,
    type           text NOT NULL CHECK (type IN ('string', 'integer', 'decimal', 'boolean', 'date', 'timestamp')),
    classification text NOT NULL CHECK (classification IN ('personal', 'non_personal')),
    PRIMARY KEY (tenant_id, field)
);

CREATE TABLE accounts (
    tenant_id           uuid NOT NULL,
    account_id          uuid NOT NULL,
    entity_id           uuid NOT NULL,
    asset_id            uuid NOT NULL,
    -- The side its balance is expected on. With checked, the side the
    -- account must not cross zero from: a deposit (C) rejects a debit that
    -- takes available below zero, a loan or receivable (D) a credit that
    -- takes booked above zero.
    normal_side         text NOT NULL CHECK (normal_side IN ('D', 'C')),
    checked             boolean NOT NULL,
    block_debits        boolean NOT NULL DEFAULT false,
    block_credits       boolean NOT NULL DEFAULT false,
    sweep_hold_id       uuid,
    type_code_allowlist text[], -- NULL allows every type code
    status              text NOT NULL CHECK (status IN ('open', 'closed')),
    created_at          timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, account_id),
    FOREIGN KEY (tenant_id, entity_id) REFERENCES entities,
    FOREIGN KEY (tenant_id, asset_id) REFERENCES assets
);

-- One row per account. Its row lock serialises every command on the account.
CREATE TABLE balances (
    tenant_id     uuid NOT NULL,
    account_id    uuid NOT NULL,
    booked        numeric(38,0) NOT NULL DEFAULT 0, -- credits minus debits, signed
    pending_debit numeric(38,0) NOT NULL DEFAULT 0 CHECK (pending_debit >= 0),
    reserved      numeric(38,0) NOT NULL DEFAULT 0 CHECK (reserved >= 0),
    pending_credit numeric(38,0) NOT NULL DEFAULT 0 CHECK (pending_credit >= 0), -- open incoming holds: shown, never spendable
    credit_limit  numeric(38,0) NOT NULL DEFAULT 0 CHECK (credit_limit >= 0),
    last_seq      bigint NOT NULL DEFAULT 0 CHECK (last_seq >= 0),
    last_hash     bytea NOT NULL DEFAULT decode(repeat('00', 32), 'hex') CHECK (octet_length(last_hash) = 32),
    PRIMARY KEY (tenant_id, account_id),
    FOREIGN KEY (tenant_id, account_id) REFERENCES accounts
);

-- The command log: every command that was answered, accepted or rejected,
-- with its stored response. Written once, complete, at the end of the
-- command, and kept: idempotency_keys is what is dropped. A key may return
-- once it is past the idempotency window, so it is not unique here.
CREATE TABLE commands (
    tenant_id        uuid NOT NULL,
    command_id       uuid NOT NULL,
    idempotency_key  text NOT NULL,
    command_type     text NOT NULL,
    request_hash     bytea NOT NULL CHECK (octet_length(request_hash) = 32),
    outcome          text NOT NULL CHECK (outcome IN ('accepted', 'rejected')),
    transaction_id   uuid,
    hold_id          uuid,
    rejection_reason text,
    -- The account a rejection is about: the one that lacks the funds, is
    -- blocked, closed or not found. NULL for an accepted command and for a
    -- rejection that names no account. The relay publishes
    -- transaction.rejected to that account's stream.
    account_id       uuid,
    entity_id        uuid, -- of that account; NULL without one, and for one the Ledger does not know
    response         bytea NOT NULL,
    actor            text NOT NULL,
    correlation_id   text,
    causation_id     text,
    traceparent      text,
    issued_at        timestamptz NOT NULL, -- by the caller (ch. 10)
    received_at      timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, command_id),
    CHECK ((outcome = 'rejected') = (rejection_reason IS NOT NULL))
);

CREATE INDEX commands_key ON commands (tenant_id, idempotency_key, received_at);

-- The idempotency store: the keys of the commands received within the
-- idempotency window plus a margin, each with the commands row that answers
-- a replay. Partitioned by day of receipt; ledger maintain drops the days
-- that are past window and margin, whole. A command issued longer ago than
-- the window is refused on its issue time before this table is read, so a
-- dropped key is never taken for a new one. A key is unique within the kept
-- days because it is written under the advisory lock of tenant and key; the
-- database enforces it only within a day.
CREATE TABLE idempotency_keys (
    tenant_id       uuid NOT NULL,
    idempotency_key text NOT NULL,
    received_at     timestamptz NOT NULL,
    command_id      uuid NOT NULL,
    PRIMARY KEY (tenant_id, idempotency_key, received_at)
) PARTITION BY RANGE (received_at);

CREATE TABLE transactions (
    tenant_id               uuid NOT NULL,
    transaction_id          uuid NOT NULL,
    idempotency_key         text NOT NULL,
    type_code               text NOT NULL,
    reverses_transaction_id uuid,
    hold_id                 uuid,
    booked_at               timestamptz NOT NULL,
    hash_version            smallint NOT NULL, -- canonical form of metadata_hash and header_hash
    metadata                jsonb NOT NULL DEFAULT '{}', -- non-personal fields only: {field: {value, salt}}
    metadata_field_hashes   jsonb NOT NULL DEFAULT '{}',
    metadata_hash           bytea NOT NULL CHECK (octet_length(metadata_hash) = 32),
    header_hash             bytea NOT NULL CHECK (octet_length(header_hash) = 32),
    correlation_id          text,
    causation_id            text,
    traceparent             text,
    actor                   text NOT NULL,
    PRIMARY KEY (tenant_id, transaction_id, booked_at),
    -- The id is a UUIDv7 built from booked_at. A lookup by id alone derives
    -- the booked_at millisecond from it and so reads one partition.
    CHECK (uuid_extract_timestamp(transaction_id) = date_trunc('milliseconds', booked_at))
) PARTITION BY RANGE (booked_at);

CREATE INDEX transactions_reverses ON transactions (tenant_id, reverses_transaction_id)
    WHERE reverses_transaction_id IS NOT NULL;

-- seq is unique per account across partitions because it is assigned under
-- the balances row lock; the database enforces it only within a partition.
CREATE TABLE postings (
    tenant_id      uuid NOT NULL,
    account_id     uuid NOT NULL,
    seq            bigint NOT NULL CHECK (seq > 0),
    transaction_id uuid NOT NULL,
    entity_id      uuid NOT NULL,
    asset_id       uuid NOT NULL,
    direction      text NOT NULL CHECK (direction IN ('D', 'C')),
    amount         numeric(38,0) NOT NULL CHECK (amount > 0),
    booked_at      timestamptz NOT NULL,
    business_date  date NOT NULL,
    value_date     date NOT NULL,
    balance_after  numeric(38,0) NOT NULL, -- booked
    -- The rest of the account's stored balance as this posting left it, so
    -- that an event's balance needs no read of the mutable balances row
    -- (ch. 5). Derived, so not in the hash.
    pending_debit_after  numeric(38,0) NOT NULL,
    reserved_after       numeric(38,0) NOT NULL,
    pending_credit_after numeric(38,0) NOT NULL,
    credit_limit_after   numeric(38,0) NOT NULL,
    hash_version   smallint NOT NULL,
    hash           bytea NOT NULL CHECK (octet_length(hash) = 32),
    PRIMARY KEY (tenant_id, account_id, seq, booked_at)
) PARTITION BY RANGE (booked_at);

CREATE INDEX postings_transaction ON postings (tenant_id, transaction_id);

-- The personal metadata fields of a transaction, in clear (book D7). Insert
-- only for the service. The redaction role deletes rows; the field hash on
-- the transaction stays.
CREATE TABLE transaction_pii (
    tenant_id      uuid NOT NULL,
    transaction_id uuid NOT NULL,
    field          text NOT NULL,
    value          text NOT NULL,
    salt           bytea NOT NULL CHECK (octet_length(salt) = 16),
    PRIMARY KEY (tenant_id, transaction_id, field)
);

CREATE TABLE hold_events (
    tenant_id      uuid NOT NULL,
    hold_id        uuid NOT NULL,
    event_seq      bigint NOT NULL CHECK (event_seq > 0),
    event          text NOT NULL CHECK (event IN ('created', 'adjusted', 'captured', 'released', 'expired')),
    account_id     uuid NOT NULL,
    entity_id      uuid NOT NULL,
    asset_id       uuid NOT NULL,
    hold_kind      text NOT NULL CHECK (hold_kind IN ('authorisation', 'earmark', 'seizure', 'collateral', 'incoming')),
    amount_after   numeric(38,0) NOT NULL CHECK (amount_after >= 0),
    -- The account's stored balance as this event left it, as on a posting.
    -- account_seq is the seq of the account's newest posting then.
    account_seq          bigint NOT NULL CHECK (account_seq >= 0),
    booked_after         numeric(38,0) NOT NULL,
    pending_debit_after  numeric(38,0) NOT NULL,
    reserved_after       numeric(38,0) NOT NULL,
    pending_credit_after numeric(38,0) NOT NULL,
    credit_limit_after   numeric(38,0) NOT NULL,
    expires_at     timestamptz,
    rank           integer,
    reason         text,
    external_ref   text,
    transaction_id uuid,
    actor          text NOT NULL,
    correlation_id text,
    causation_id   text,
    traceparent    text,
    occurred_at    timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, hold_id, event_seq, occurred_at)
) PARTITION BY RANGE (occurred_at);

-- One row per hold while it is open. last_event_seq is the event_seq of the
-- hold's newest event, assigned under the balances row lock like postings.seq.
CREATE TABLE open_holds (
    tenant_id      uuid NOT NULL,
    hold_id        uuid NOT NULL,
    account_id     uuid NOT NULL,
    hold_kind      text NOT NULL CHECK (hold_kind IN ('authorisation', 'earmark', 'seizure', 'collateral', 'incoming')),
    amount         numeric(38,0) NOT NULL CHECK (amount >= 0),
    expires_at     timestamptz,
    rank           integer,
    reason         text,
    external_ref   text,
    last_event_seq bigint NOT NULL CHECK (last_event_seq > 0),
    PRIMARY KEY (tenant_id, hold_id),
    FOREIGN KEY (tenant_id, account_id) REFERENCES accounts,
    CHECK (expires_at IS NULL OR hold_kind = 'authorisation')
);

CREATE INDEX open_holds_account ON open_holds (tenant_id, account_id);
CREATE INDEX open_holds_expiry ON open_holds (tenant_id, expires_at) WHERE expires_at IS NOT NULL;

CREATE TABLE chain_roots (
    tenant_id uuid NOT NULL,
    root_id   uuid NOT NULL,
    cut_at    timestamptz NOT NULL,
    root_hash bytea NOT NULL CHECK (octet_length(root_hash) = 32),
    signature bytea NOT NULL,
    key_id    text NOT NULL,
    PRIMARY KEY (tenant_id, root_id)
);
