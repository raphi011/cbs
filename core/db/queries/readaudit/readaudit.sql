-- name: Insert :exec
INSERT INTO read_audit (tenant_id, read_id, occurred_at, subject, operation, account_id)
VALUES ($1, $2, $3, $4, $5, $6);
