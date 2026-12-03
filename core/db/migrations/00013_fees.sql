-- +goose Up

-- The terms of the current account's monthly fee, and the calendar whose
-- business dates say when a month has ended. A version from before has no
-- fee; the owner gives it its tenant's calendar, which the forced policies
-- would hide.
ALTER TABLE product_versions NO FORCE ROW LEVEL SECURITY;
ALTER TABLE calendars NO FORCE ROW LEVEL SECURITY;
ALTER TABLE product_versions
    ADD COLUMN calendar_id            uuid,
    ADD COLUMN monthly_fee            numeric NOT NULL DEFAULT 0 CHECK (monthly_fee >= 0), -- in the asset's smallest unit
    ADD COLUMN fee_insufficient_funds text NOT NULL DEFAULT 'overdraw'
        CHECK (fee_insufficient_funds IN ('overdraw', 'partial', 'defer', 'waive')),
    ADD FOREIGN KEY (tenant_id, calendar_id) REFERENCES calendars;
UPDATE product_versions v
SET calendar_id = (SELECT c.calendar_id FROM calendars c WHERE c.tenant_id = v.tenant_id ORDER BY c.calendar_id LIMIT 1);
ALTER TABLE calendars FORCE ROW LEVEL SECURITY;
ALTER TABLE product_versions FORCE ROW LEVEL SECURITY;

-- The fee of one account for one calendar month, with what it was computed
-- from. What is neither charged nor waived is open: deferred.
CREATE TABLE fee_charges (
    tenant_id          uuid NOT NULL,
    account_id         uuid NOT NULL,
    period             date NOT NULL CHECK (extract(day FROM period) = 1), -- the month's first day
    product_version    integer NOT NULL,
    monthly_fee        numeric NOT NULL,
    days               integer NOT NULL, -- of the month that the account was active
    days_in_period     integer NOT NULL,
    insufficient_funds text NOT NULL,
    amount             numeric NOT NULL CHECK (amount >= 0), -- the fee: monthly_fee by days, rounded half even
    charged            numeric NOT NULL DEFAULT 0 CHECK (charged >= 0), -- booked at the Ledger
    waived             numeric NOT NULL DEFAULT 0 CHECK (waived >= 0),
    pending_key        text, -- the command whose Ledger posting is not answered yet
    created_at         timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, account_id, period),
    FOREIGN KEY (tenant_id, account_id) REFERENCES accounts,
    CHECK (charged + waived <= amount)
);

ALTER TABLE fee_charges ENABLE ROW LEVEL SECURITY;
ALTER TABLE fee_charges FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON fee_charges USING (tenant_id = current_setting('cbs.tenant_id')::uuid);
GRANT SELECT, INSERT, UPDATE ON fee_charges TO core_app;
