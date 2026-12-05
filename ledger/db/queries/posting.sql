-- The shared calendar lock of the given assets' calendars, held against
-- CloseDay. See dayclose.sql for why it is an advisory lock. In the order of
-- the calendar ids: two postings over the same two calendars that took them
-- in opposite orders would each wait behind a close of the other's.
-- name: LockCalendarsOfAssets :exec
SELECT pg_advisory_xact_lock_shared(hashtextextended(c.tenant_id::text || ':calendar:' || c.calendar_id::text, 0))
FROM (SELECT DISTINCT tenant_id, calendar_id FROM assets WHERE asset_id = ANY(sqlc.arg(asset_ids)::uuid[])
      ORDER BY calendar_id) c;

-- Read only after LockCalendarsOfAssets, in a statement of its own: the
-- snapshot of the locking statement is older than a close it waited for.
-- name: GetBusinessDatesOfAssets :many
SELECT a.asset_id, c.current_business_date
FROM assets a
JOIN calendars c ON c.tenant_id = a.tenant_id AND c.calendar_id = a.calendar_id
WHERE a.asset_id = ANY(sqlc.arg(asset_ids)::uuid[]);

-- The row lock every command on an account takes first, in account id order.
-- name: LockBalances :many
SELECT * FROM balances WHERE account_id = ANY(sqlc.arg(account_ids)::uuid[]) ORDER BY account_id FOR UPDATE;

-- Read only after LockBalances.
-- name: GetAccounts :many
SELECT * FROM accounts WHERE account_id = ANY(sqlc.arg(account_ids)::uuid[]);

-- name: InsertTransaction :exec
INSERT INTO transactions (tenant_id, transaction_id, idempotency_key, type_code, reverses_transaction_id, hold_id,
    booked_at, hash_version, metadata, metadata_field_hashes, metadata_hash, header_hash, correlation_id,
    causation_id, traceparent, actor)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16);

-- name: InsertPosting :exec
INSERT INTO postings (tenant_id, account_id, seq, transaction_id, entity_id, asset_id, direction, amount, booked_at,
    business_date, value_date, balance_after, pending_debit_after, reserved_after, pending_credit_after,
    credit_limit_after, hash_version, hash)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18);

-- Everything a posting or a hold changes; credit_limit is a constraint.
-- name: UpdateBalance :exec
UPDATE balances SET booked = $2, pending_debit = $3, reserved = $4, last_seq = $5, last_hash = $6, pending_credit = $7
WHERE account_id = $1;

-- Serialises reversals of one transaction. Taken before the lookup of an
-- earlier reversal, so of two concurrent ones the second finds the first.
-- name: LockReversal :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(tenant_id)::uuid::text || ':reversal:' || sqlc.arg(transaction_id)::uuid::text, 0));

-- name: GetReversalOf :one
SELECT transaction_id FROM transactions WHERE reverses_transaction_id = sqlc.arg(transaction_id)::uuid LIMIT 1;

-- name: InsertTransactionPII :exec
INSERT INTO transaction_pii (tenant_id, transaction_id, field, value, salt) VALUES ($1, $2, $3, $4, $5);
