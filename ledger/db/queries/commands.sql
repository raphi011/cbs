-- name: GetTenantStatus :one
SELECT status FROM tenants WHERE tenant_id = $1;

-- Serialises commands that carry the same key. Taken before the lookup, so
-- of two concurrent sends the second finds the row the first committed.
-- name: LockIdempotencyKey :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(tenant_id)::uuid::text || ':command:' || sqlc.arg(idempotency_key)::text, 0));

-- The command a key answers with, if the key was received since the given
-- time: now less window and margin. Older keys are as good as dropped,
-- whether maintain has run or not. Under LockIdempotencyKey.
-- name: GetCommandOfKey :one
SELECT c.* FROM idempotency_keys k
JOIN commands c ON c.tenant_id = k.tenant_id AND c.command_id = k.command_id
WHERE k.idempotency_key = $1 AND k.received_at >= sqlc.arg(since)::timestamptz
ORDER BY k.received_at DESC LIMIT 1;

-- The newest command under a key in the log, however old.
-- name: GetLastCommand :one
SELECT * FROM commands WHERE idempotency_key = $1 ORDER BY received_at DESC, command_id DESC LIMIT 1;

-- name: InsertCommand :exec
INSERT INTO commands (tenant_id, command_id, idempotency_key, command_type, request_hash, outcome, transaction_id,
    hold_id, rejection_reason, response, actor, correlation_id, causation_id, traceparent, issued_at, received_at,
    account_id, entity_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, sqlc.narg(account_id),
    (SELECT a.entity_id FROM accounts a WHERE a.tenant_id = $1 AND a.account_id = sqlc.narg(account_id)));

-- name: InsertIdempotencyKey :exec
INSERT INTO idempotency_keys (tenant_id, idempotency_key, received_at, command_id) VALUES ($1, $2, $3, $4);
