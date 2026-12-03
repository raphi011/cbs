-- +goose Up

-- The Ledger's published interface, read by the Gateway's relay from step 3.
-- Partitioned tables are published under the parent's name.
CREATE PUBLICATION ledger_events
    FOR TABLE transactions, postings, hold_events, commands, balances, transaction_pii
    WITH (publish = 'insert, update', publish_via_partition_root = true);
