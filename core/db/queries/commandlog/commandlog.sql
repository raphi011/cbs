-- name: Lock :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(tenant_id)::uuid::text || ':command:' || sqlc.arg(idempotency_key)::text, 0));

-- name: OfKey :one
-- The command the key answers with, among the keys received since then.
SELECT command_id FROM idempotency_keys
WHERE idempotency_key = $1 AND received_at >= sqlc.arg(since)::timestamptz
ORDER BY received_at DESC LIMIT 1;

-- name: InsertKey :exec
INSERT INTO idempotency_keys (tenant_id, idempotency_key, received_at, command_id) VALUES ($1, $2, $3, $4);

-- name: Get :one
SELECT * FROM command_log WHERE command_id = $1;

-- name: Insert :exec
INSERT INTO command_log (tenant_id, command_id, idempotency_key, command_type, request_hash, outcome, rejection_reason, response,
    account_id, intent_id, actor, correlation_id, traceparent, issued_at, received_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15);
