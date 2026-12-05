-- +goose Up

-- The simulated rail's payments: one row per end-to-end reference, so a
-- message that is delivered twice finds its row. status says how far the
-- payment is at Core; a step moves it from the status it read, or not at
-- all. capturing and releasing: an answer of the scheme took the held
-- payment and is asking Core.
CREATE TABLE simrail_payments (
    tenant_id         uuid NOT NULL,
    ref               text NOT NULL CHECK (octet_length(ref) BETWEEN 1 AND 100),
    direction         text NOT NULL CHECK (direction IN ('in', 'out')),
    status            text NOT NULL,
    amount            numeric(38, 0) NOT NULL CHECK (amount > 0),
    -- The payment as the rail gave it: personal data, kept until Core has
    -- it with the first booking.
    identifier_type   text,
    identifier        text,
    counterparty_name text,
    reference_text    text,
    -- What the first step decided, written before it asks Core, so that a
    -- retry repeats that call and decides nothing anew: the account to book
    -- on or to hold (Core's id), or the reason to hold a payment in in
    -- suspense. Later account_id is the account the payment was booked on.
    account_id        uuid,
    suspense_reason   text,
    hold_id           uuid,
    suspense_item_id  uuid,
    reason            text NOT NULL DEFAULT '', -- why it is rejected, refused or failed
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, ref),
    CHECK (CASE direction
        WHEN 'in' THEN status IN ('received', 'posted', 'rejected', 'suspense', 'applied', 'returned')
        ELSE status IN ('requested', 'refused', 'held', 'capturing', 'releasing', 'released', 'captured', 'failed', 'returned', 'suspense', 'applied')
    END),
    CHECK (status IN ('received', 'requested', 'held', 'capturing')
        OR (identifier IS NULL AND counterparty_name IS NULL AND reference_text IS NULL))
);

-- A posting on the rail's settlement account that the scheme has to settle:
-- 'in' is money the scheme owes the bank, 'out' the reverse. step is the
-- step of the payment that booked it. cycle is empty until a cycle takes it.
CREATE TABLE simrail_legs (
    tenant_id uuid NOT NULL,
    ref       text NOT NULL,
    step      text NOT NULL,
    direction text NOT NULL CHECK (direction IN ('in', 'out')),
    amount    numeric(38, 0) NOT NULL CHECK (amount > 0),
    cycle     text,
    PRIMARY KEY (tenant_id, ref, step),
    FOREIGN KEY (tenant_id, ref) REFERENCES simrail_payments
);
CREATE INDEX simrail_legs_cycle ON simrail_legs (tenant_id, cycle);

-- The cycles the scheme settled. A cycle takes its legs with this row, once.
CREATE TABLE simrail_cycles (
    tenant_id  uuid NOT NULL,
    cycle      text NOT NULL CHECK (octet_length(cycle) BETWEEN 1 AND 100),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, cycle)
);

ALTER TABLE simrail_payments ENABLE ROW LEVEL SECURITY;
ALTER TABLE simrail_payments FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON simrail_payments USING (tenant_id = current_setting('cbs.tenant_id')::uuid);
ALTER TABLE simrail_legs ENABLE ROW LEVEL SECURITY;
ALTER TABLE simrail_legs FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON simrail_legs USING (tenant_id = current_setting('cbs.tenant_id')::uuid);
ALTER TABLE simrail_cycles ENABLE ROW LEVEL SECURITY;
ALTER TABLE simrail_cycles FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON simrail_cycles USING (tenant_id = current_setting('cbs.tenant_id')::uuid);

GRANT SELECT, INSERT, UPDATE ON simrail_payments, simrail_legs TO gateway_app;
GRANT SELECT, INSERT ON simrail_cycles TO gateway_app;
