-- Dev and CI only, as 01-ledger.sql. All grants are in gateway/db/migrations.
CREATE ROLE gateway_owner LOGIN PASSWORD 'gateway_owner';
CREATE ROLE gateway_app LOGIN PASSWORD 'gateway_app';
CREATE ROLE gateway_relay LOGIN REPLICATION PASSWORD 'gateway_relay';
CREATE DATABASE cbs_gateway OWNER gateway_owner;
CREATE DATABASE cbs_stack_gateway OWNER gateway_owner;
