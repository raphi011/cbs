-- +goose Up

-- River's tables are bookkeeping across tenants: no tenant column, no
-- row-level security. A job of one tenant names it in its arguments.
GRANT SELECT, INSERT, UPDATE, DELETE ON river_job, river_leader, river_queue, river_notification TO core_app;
GRANT USAGE ON SEQUENCE river_job_id_seq, river_notification_id_seq TO core_app;

-- An intent the recovery job gave up on is stuck, until staff resolve it:
-- done if the Ledger executed it, failed if it never did.
ALTER TABLE intents
    ADD COLUMN attempts   integer NOT NULL DEFAULT 0, -- failed recovery passes
    ADD COLUMN last_error text,
    DROP CONSTRAINT intents_status_check,
    DROP CONSTRAINT intents_check,
    ADD CONSTRAINT intents_status_check CHECK (status IN ('pending', 'stuck', 'done', 'failed')),
    ADD CONSTRAINT intents_check CHECK ((status IN ('done', 'failed')) = (completed_at IS NOT NULL));
CREATE INDEX intents_stuck ON intents (tenant_id, created_at) WHERE status = 'stuck';
-- A stuck intent holds an account's later changes back like a pending one.
DROP INDEX intents_account_pending;
CREATE INDEX intents_account_open ON intents (tenant_id, account_id) WHERE status IN ('pending', 'stuck');

-- A business calendar: the Ledger's calendar, and when its days end.
-- Business date D closes at cut_off, local time of zone, on D; 24:00 is the
-- end of that day.
CREATE TABLE calendars (
    tenant_id             uuid NOT NULL,
    calendar_id           uuid NOT NULL, -- the Ledger's id
    cut_off               time NOT NULL CHECK (cut_off > '00:00'),
    zone                  text NOT NULL, -- IANA name
    weekdays              smallint[] NOT NULL CHECK (cardinality(weekdays) > 0 AND weekdays <@ ARRAY[1, 2, 3, 4, 5, 6, 7]::smallint[]), -- business days, 1 is Monday
    current_business_date date NOT NULL, -- as the Ledger last confirmed it
    closed_at             timestamptz, -- when the day before it was closed
    PRIMARY KEY (tenant_id, calendar_id)
);

-- The days that differ from the calendar's weekdays: a holiday, or a
-- weekend day that is worked.
CREATE TABLE calendar_days (
    tenant_id   uuid NOT NULL,
    calendar_id uuid NOT NULL,
    day         date NOT NULL,
    business    boolean NOT NULL,
    PRIMARY KEY (tenant_id, calendar_id, day),
    FOREIGN KEY (tenant_id, calendar_id) REFERENCES calendars
);

-- +goose StatementBegin
DO $$
DECLARE
    t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['calendars', 'calendar_days'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY tenant_isolation ON %I USING (tenant_id = current_setting(''cbs.tenant_id'')::uuid)', t);
    END LOOP;
END
$$;
-- +goose StatementEnd

GRANT SELECT, INSERT, UPDATE ON calendars, calendar_days TO core_app;
