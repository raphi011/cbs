-- The calendar of an account's asset, locked against CloseDay. A hold command
-- names no asset, so this reads accounts.asset_id before the balance lock;
-- the column never changes.
-- name: LockCalendarOfAccount :exec
SELECT pg_advisory_xact_lock_shared(hashtextextended(s.tenant_id::text || ':calendar:' || s.calendar_id::text, 0))
FROM accounts a
JOIN assets s ON s.tenant_id = a.tenant_id AND s.asset_id = a.asset_id
WHERE a.account_id = $1;

-- Read only after LockBalances.
-- name: GetOpenHold :one
SELECT * FROM open_holds WHERE hold_id = $1 AND account_id = $2;

-- name: ListOpenHolds :many
SELECT * FROM open_holds WHERE account_id = $1 ORDER BY hold_id;

-- name: InsertOpenHold :exec
INSERT INTO open_holds (tenant_id, hold_id, account_id, hold_kind, amount, expires_at, rank, reason, external_ref,
    last_event_seq)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);

-- name: UpdateOpenHold :exec
UPDATE open_holds SET amount = $2, last_event_seq = $3 WHERE hold_id = $1;

-- name: DeleteOpenHold :exec
DELETE FROM open_holds WHERE hold_id = $1;

-- name: InsertHoldEvent :exec
INSERT INTO hold_events (tenant_id, hold_id, event_seq, event, account_id, entity_id, asset_id, hold_kind,
    amount_after, expires_at, rank, reason, external_ref, transaction_id, actor, correlation_id, causation_id,
    traceparent, occurred_at, account_seq, booked_after, pending_debit_after, reserved_after, pending_credit_after,
    credit_limit_after)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23,
    $24, $25);

-- Where the expiry worker has work. Read without a lock: it only says which
-- balances to lock.
-- name: ListAccountsWithExpiredHolds :many
SELECT DISTINCT account_id FROM open_holds WHERE expires_at <= sqlc.arg(now)::timestamptz ORDER BY account_id;

-- The expiry worker's claim, under the account's balance lock.
-- name: ClaimExpiredHolds :many
SELECT * FROM open_holds
WHERE account_id = $1 AND expires_at <= sqlc.arg(now)::timestamptz
ORDER BY hold_id
FOR UPDATE SKIP LOCKED;
