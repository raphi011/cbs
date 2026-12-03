-- Dev and CI only, as 01-ledger.sql. All grants are in core/db/migrations.
-- core_relay and core_redaction arrive with the tables they are for.
CREATE ROLE core_owner LOGIN PASSWORD 'core_owner';
CREATE ROLE core_app LOGIN PASSWORD 'core_app';
CREATE DATABASE cbs_core OWNER core_owner;
