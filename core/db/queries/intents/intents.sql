-- name: Insert :exec
INSERT INTO intents (tenant_id, intent_id, idempotency_key, command_type, request_hash, account_id, ledger_request,
    status, actor, correlation_id, traceparent, created_at, executes, hook_request, hook_policy_version, issued_at, divert_request)
VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', $8, $9, $10, $11, $12, $13, $14, $15, $16);

-- name: Get :one
SELECT * FROM intents WHERE intent_id = $1;

-- name: Done :exec
UPDATE intents SET status = 'done', completed_at = $2 WHERE intent_id = $1;

-- name: ListPending :many
SELECT * FROM intents WHERE status = 'pending' AND created_at <= $1 ORDER BY created_at, intent_id;

-- name: PendingOn :one
SELECT EXISTS (
    SELECT 1 FROM intents
    WHERE account_id = sqlc.arg(account_id)::uuid AND status IN ('pending', 'stuck') AND executes = ANY(sqlc.arg(executes)::text[])
);

-- name: Failed :one
-- One more failed recovery pass. The intent is stuck once it has had max.
UPDATE intents SET attempts = attempts + 1, last_error = sqlc.arg(last_error),
    status = CASE WHEN attempts + 1 >= sqlc.arg(max)::integer THEN 'stuck' ELSE status END
WHERE intent_id = sqlc.arg(intent_id) AND status = 'pending'
RETURNING status;

-- name: ListStuck :many
SELECT * FROM intents WHERE status = 'stuck' ORDER BY created_at, intent_id LIMIT $1;

-- name: Lock :one
SELECT * FROM intents WHERE intent_id = $1 FOR UPDATE;

-- name: Fail :exec
UPDATE intents SET status = 'failed', completed_at = $2 WHERE intent_id = $1;
