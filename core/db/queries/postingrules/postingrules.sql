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

-- The internal accounts the rules name that an entity the Ledger has lacks
-- in an active asset.
-- name: Missing :many
SELECT e.entity_id::uuid AS entity_id, a.asset_id::uuid AS asset_id, r.code
FROM entities e
CROSS JOIN assets a
CROSS JOIN (SELECT DISTINCT internal_account_code AS code FROM posting_rules) r
WHERE e.entity_id IS NOT NULL AND a.status = 'active'
  AND NOT EXISTS (SELECT 1 FROM internal_accounts i
                  WHERE i.code = r.code AND i.asset_id = a.asset_id AND i.entity_id = e.entity_id)
ORDER BY 1, 2, 3;
