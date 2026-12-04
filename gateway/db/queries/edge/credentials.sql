-- name: Get :one
SELECT tenant_id, scopes, revoked_at FROM credentials WHERE subject = $1;

-- name: Insert :exec
INSERT INTO credentials (subject, tenant_id, scopes) VALUES ($1, $2, $3);

-- name: List :many
SELECT * FROM credentials WHERE tenant_id = $1 ORDER BY created_at, subject;

-- name: Revoke :execrows
UPDATE credentials SET revoked_at = now() WHERE subject = $1 AND revoked_at IS NULL;
