-- Dev and CI only. Roles are cluster objects and the owner role must exist
-- before it can run migrations, so they are created here by the superuser.
-- All grants are in ledger/db/migrations.
CREATE ROLE ledger_owner LOGIN PASSWORD 'ledger_owner';
CREATE ROLE ledger_app LOGIN PASSWORD 'ledger_app';
CREATE ROLE ledger_relay LOGIN REPLICATION PASSWORD 'ledger_relay';
CREATE ROLE ledger_redaction LOGIN PASSWORD 'ledger_redaction';
CREATE DATABASE cbs_ledger OWNER ledger_owner;
-- The stack of compose.yaml (profile "stack").
CREATE DATABASE cbs_stack_ledger OWNER ledger_owner;
