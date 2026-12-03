-- name: Insert :exec
INSERT INTO intents (tenant_id, intent_id, idempotency_key, command_type, request_hash, account_id, ledger_request,
    status, actor, correlation_id, traceparent, created_at, executes)
VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', $8, $9, $10, $11, $12);

-- name: ByKey :one
SELECT * FROM intents WHERE idempotency_key = $1;

-- name: Done :exec
UPDATE intents SET status = 'done', completed_at = $2 WHERE intent_id = $1;

-- name: ListPending :many
SELECT * FROM intents WHERE status = 'pending' AND created_at <= $1 ORDER BY created_at, intent_id;

-- name: PendingOn :one
SELECT EXISTS (
    SELECT 1 FROM intents
    WHERE account_id = sqlc.arg(account_id)::uuid AND status = 'pending' AND executes = ANY(sqlc.arg(executes)::text[])
);
