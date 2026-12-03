-- name: GetTenantStatus :one
SELECT status FROM tenants WHERE tenant_id = $1;

-- Serialises commands that carry the same key. Taken before the lookup, so
-- of two concurrent sends the second finds the row the first committed.
-- name: LockIdempotencyKey :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(tenant_id)::uuid::text || ':command:' || sqlc.arg(idempotency_key)::text, 0));

-- name: GetCommand :one
SELECT * FROM commands WHERE idempotency_key = $1;

-- name: InsertCommand :exec
INSERT INTO commands (tenant_id, idempotency_key, command_type, request_hash, outcome, transaction_id, hold_id,
    rejection_reason, response, actor, correlation_id, causation_id, traceparent, received_at, account_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15);
