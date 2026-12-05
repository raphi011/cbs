-- name: Insert :exec
INSERT INTO approvals (tenant_id, approval_id, command_type, request, account_id, entity_id, status, maker, idempotency_key, requested_at)
VALUES ($1, $2, $3, $4, $5, $6, 'pending', $7, $8, $9);

-- name: Lock :one
SELECT * FROM approvals WHERE approval_id = $1 FOR UPDATE;

-- name: Decide :exec
UPDATE approvals SET status = $2, checker = $3, decision_key = $4, decided_at = $5 WHERE approval_id = $1;

-- Of the given entities, which leaves out the approvals about the whole
-- tenant; every approval if there are none given.
-- name: List :many
SELECT * FROM approvals
WHERE status = sqlc.arg(status)
  AND (sqlc.narg(entities)::uuid[] IS NULL OR entity_id = ANY (sqlc.narg(entities)::uuid[]))
ORDER BY approval_id DESC LIMIT sqlc.arg(max);
