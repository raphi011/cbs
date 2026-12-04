-- Dev and CI only, as 01-ledger.sql. All grants are in core/db/migrations.
-- core_redaction arrives with the first personal data.
CREATE ROLE core_owner LOGIN PASSWORD 'core_owner';
CREATE ROLE core_app LOGIN PASSWORD 'core_app';
CREATE ROLE core_relay LOGIN REPLICATION PASSWORD 'core_relay';
CREATE DATABASE cbs_core OWNER core_owner;
CREATE DATABASE cbs_stack_core OWNER core_owner;
