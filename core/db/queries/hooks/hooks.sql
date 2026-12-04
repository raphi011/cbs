-- name: Current :one
SELECT * FROM hook_policies WHERE type_code = $1 ORDER BY version DESC LIMIT 1;

-- name: Get :one
SELECT * FROM hook_policies WHERE type_code = $1 AND version = $2;

-- The next version of the type code. Two at once: the second fails on the
-- key, and its Approve can be sent again.
-- name: Set :exec
INSERT INTO hook_policies (tenant_id, type_code, version, mode, timeout_ms, approval_id, set_at)
SELECT sqlc.arg(tenant_id), sqlc.arg(type_code),
    (SELECT coalesce(max(version), 0) + 1 FROM hook_policies WHERE type_code = sqlc.arg(type_code)),
    sqlc.arg(mode), sqlc.arg(timeout_ms), sqlc.arg(approval_id), sqlc.arg(set_at);

-- name: Decided :one
SELECT * FROM hook_decisions WHERE intent_id = $1;

-- name: Record :exec
INSERT INTO hook_decisions (tenant_id, intent_id, idempotency_key, type_code, policy_version, outcome, reason, reference, decided_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);
