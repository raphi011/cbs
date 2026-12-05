-- +goose Up

-- The constraints of the account's main ledger account, as the Ledger last
-- accepted them. The Ledger replaces all of them at once, so Core restates
-- these with every change.
ALTER TABLE accounts
    ADD COLUMN block_debits  boolean NOT NULL DEFAULT false,
    ADD COLUMN block_credits boolean NOT NULL DEFAULT false,
    ADD COLUMN credit_limit  numeric(38,0) NOT NULL DEFAULT 0 CHECK (credit_limit >= 0),
    -- Set while the account is frozen: the Ledger's hold that the account's
    -- sweep flag points at. A frozen account blocks debits.
    ADD COLUMN freeze_hold_id uuid CHECK (freeze_hold_id IS NULL OR block_debits);

CREATE INDEX intents_account_pending ON intents (tenant_id, account_id) WHERE status = 'pending';

-- A party is the customer master's id, whether it is a natural or a legal
-- person, and the status its identity check gave it. The kind never
-- changes (book D18). Names and addresses are not Core's.
CREATE TABLE parties (
    tenant_id uuid NOT NULL,
    party_id  text NOT NULL CHECK (length(party_id) BETWEEN 1 AND 255),
    kind      text NOT NULL CHECK (kind IN ('natural', 'legal')),
    status    text NOT NULL CHECK (status IN ('unverified', 'verified')),
    PRIMARY KEY (tenant_id, party_id)
);

-- One role per party and account.
CREATE TABLE party_roles (
    tenant_id  uuid NOT NULL,
    account_id uuid NOT NULL,
    party_id   text NOT NULL,
    role       text NOT NULL CHECK (role IN ('owner', 'joint_holder', 'signatory', 'beneficiary')),
    PRIMARY KEY (tenant_id, account_id, party_id),
    FOREIGN KEY (tenant_id, account_id) REFERENCES accounts,
    FOREIGN KEY (tenant_id, party_id) REFERENCES parties
);
CREATE INDEX party_roles_party ON party_roles (tenant_id, party_id);

-- A maker's command that waits for a checker. It is decided once, by
-- someone else.
CREATE TABLE approvals (
    tenant_id       uuid NOT NULL,
    approval_id     uuid NOT NULL,
    command_type    text NOT NULL,
    request         bytea NOT NULL, -- the serialised cbs.core.v1.PendingCommand
    account_id      uuid, -- absent: the command opens the account
    -- The legal entity the command is about: the checker needs it too.
    -- Absent: the whole tenant, which needs every entity.
    entity_id       uuid,
    status          text NOT NULL CHECK (status IN ('pending', 'approved', 'rejected')),
    maker           text NOT NULL,
    idempotency_key text NOT NULL, -- of the maker's command
    requested_at    timestamptz NOT NULL,
    checker         text,
    decision_key    text, -- the idempotency key of Approve or Reject
    decided_at      timestamptz,
    PRIMARY KEY (tenant_id, approval_id),
    CHECK ((status = 'pending') = (checker IS NULL)),
    CHECK ((checker IS NULL) = (decision_key IS NULL) AND (checker IS NULL) = (decided_at IS NULL)),
    CHECK (checker <> maker)
);
CREATE INDEX approvals_status ON approvals (tenant_id, status, approval_id);

-- +goose StatementBegin
DO $$
DECLARE
    t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['parties', 'party_roles', 'approvals'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY tenant_isolation ON %I USING (tenant_id = current_setting(''cbs.tenant_id'')::uuid)', t);
    END LOOP;
END
$$;
-- +goose StatementEnd

GRANT SELECT, INSERT, UPDATE ON parties, approvals TO core_app;
-- A role that is removed is deleted; the approval keeps what was asked.
GRANT SELECT, INSERT, UPDATE, DELETE ON party_roles TO core_app;
