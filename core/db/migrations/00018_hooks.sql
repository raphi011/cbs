-- +goose Up

-- The pre-commit hook of a transaction type. A change is a new version; the
-- newest of a type code applies, and a type code without a row has no hook.
-- Fail-open is the tenant's decision: every version names the approval a
-- checker gave it.
CREATE TABLE hook_policies (
    tenant_id   uuid NOT NULL,
    type_code   text NOT NULL,
    version     integer NOT NULL CHECK (version > 0),
    -- What happens to a command when the hook does not answer in time:
    -- rejected, or it goes on. off: the type has no hook from here on.
    mode        text NOT NULL CHECK (mode IN ('fail_closed', 'fail_open', 'off')),
    timeout_ms  integer NOT NULL CHECK (timeout_ms BETWEEN 0 AND 10000),
    approval_id uuid NOT NULL,
    set_at      timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, type_code, version),
    FOREIGN KEY (tenant_id, approval_id) REFERENCES approvals,
    CHECK ((mode = 'off') = (timeout_ms = 0))
);

-- What the hook said about a command, or that it said nothing: one per
-- intent, written before the command goes on to the Ledger or is rejected.
CREATE TABLE hook_decisions (
    tenant_id       uuid NOT NULL,
    intent_id       uuid NOT NULL,
    idempotency_key text NOT NULL, -- of Core's command
    type_code       text NOT NULL,
    policy_version  integer NOT NULL, -- the policy the command was asked under
    outcome         text NOT NULL CHECK (outcome IN ('allowed', 'vetoed', 'failed_open', 'failed_closed')),
    reason          text NOT NULL, -- the hook's, or why there is no answer
    reference       text NOT NULL, -- the hook's own, such as its case
    decided_at      timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, intent_id),
    FOREIGN KEY (tenant_id, intent_id) REFERENCES intents,
    FOREIGN KEY (tenant_id, type_code, policy_version) REFERENCES hook_policies
);

-- The console lists the newest decisions.
CREATE INDEX hook_decisions_newest ON hook_decisions (tenant_id, decided_at DESC);

-- An intent whose command has a hook carries what the hook is asked, and
-- the policy version that was the newest when the command came in.
ALTER TABLE intents
    ADD COLUMN hook_request        bytea, -- a serialised cbs.ports.v1.PreCommitRequest
    ADD COLUMN hook_policy_version integer,
    ADD CONSTRAINT intents_hook_check CHECK ((hook_request IS NULL) = (hook_policy_version IS NULL));

ALTER TABLE hook_policies ENABLE ROW LEVEL SECURITY;
ALTER TABLE hook_policies FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON hook_policies USING (tenant_id = current_setting('cbs.tenant_id')::uuid);
ALTER TABLE hook_decisions ENABLE ROW LEVEL SECURITY;
ALTER TABLE hook_decisions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON hook_decisions USING (tenant_id = current_setting('cbs.tenant_id')::uuid);

-- Both are history: a correction is a new row.
GRANT SELECT, INSERT ON hook_policies, hook_decisions TO core_app;
