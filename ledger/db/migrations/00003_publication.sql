-- +goose Up

-- The Ledger's published interface, read by the Gateway's relay: a contract
-- of these tables and columns (ch. 5). Append-only tables only, so inserts
-- only; the relay refuses a table that lacks a column it reads. A column that
-- is not listed never leaves the database: hashes, salts, stored responses.
-- Partitioned tables are published under the parent's name.
CREATE PUBLICATION ledger_events FOR TABLE
    transactions (tenant_id, transaction_id, type_code, reverses_transaction_id, hold_id, booked_at, metadata,
        correlation_id, causation_id, traceparent, actor),
    postings (tenant_id, account_id, seq, transaction_id, entity_id, asset_id, direction, amount, business_date,
        value_date, balance_after, pending_debit_after, reserved_after, pending_credit_after, credit_limit_after),
    hold_events (tenant_id, hold_id, event_seq, event, account_id, entity_id, asset_id, hold_kind, amount_after,
        account_seq, booked_after, pending_debit_after, reserved_after, pending_credit_after, credit_limit_after,
        expires_at, rank, reason, external_ref, transaction_id, actor, correlation_id, causation_id, traceparent,
        occurred_at),
    commands (tenant_id, idempotency_key, command_type, outcome, rejection_reason, account_id, entity_id, actor,
        correlation_id, causation_id, traceparent, received_at),
    transaction_pii (tenant_id, transaction_id, field, value)
    WITH (publish = 'insert', publish_via_partition_root = true);
