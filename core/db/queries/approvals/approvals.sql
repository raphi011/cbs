-- name: Insert :exec
INSERT INTO approvals (tenant_id, approval_id, command_type, request, account_id, status, maker, idempotency_key, requested_at)
VALUES ($1, $2, $3, $4, $5, 'pending', $6, $7, $8);

-- name: Lock :one
SELECT * FROM approvals WHERE approval_id = $1 FOR UPDATE;

-- name: Decide :exec
UPDATE approvals SET status = $2, checker = $3, decision_key = $4, decided_at = $5 WHERE approval_id = $1;

-- name: List :many
SELECT * FROM approvals WHERE status = $1 ORDER BY approval_id DESC LIMIT $2;
