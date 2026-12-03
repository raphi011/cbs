-- name: InsertInternalAccount :exec
INSERT INTO internal_accounts (tenant_id, code, asset_id, entity_id, ledger_account_id) VALUES ($1, $2, $3, $4, $5);

-- name: InsertRule :exec
INSERT INTO posting_rules (tenant_id, type_code, customer_direction, internal_account_code, gl_debit, gl_credit)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: Resolve :one
SELECT r.customer_direction, i.ledger_account_id
FROM posting_rules r
JOIN internal_accounts i ON i.tenant_id = r.tenant_id AND i.code = r.internal_account_code
WHERE r.type_code = sqlc.arg(type_code) AND i.asset_id = sqlc.arg(asset_id) AND i.entity_id = sqlc.arg(entity_id);
