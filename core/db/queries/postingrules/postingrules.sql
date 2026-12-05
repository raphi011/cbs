-- name: InsertCode :exec
INSERT INTO internal_account_codes (tenant_id, code, normal_side) VALUES ($1, $2, $3);

-- name: InsertInternalAccount :exec
INSERT INTO internal_accounts (tenant_id, code, asset_id, entity_id, ledger_account_id) VALUES ($1, $2, $3, $4, $5);

-- name: InsertLeg :exec
INSERT INTO posting_rule_legs (tenant_id, type_code, leg, direction, internal_account_code, gl_code)
VALUES ($1, $2, $3, $4, $5, $6);

-- The legs of a type code in order, each internal one with its ledger
-- account for the asset and entity, if the entity has it.
-- name: Legs :many
SELECT l.direction, l.internal_account_code, i.ledger_account_id
FROM posting_rule_legs l
LEFT JOIN internal_accounts i ON i.tenant_id = l.tenant_id AND i.code = l.internal_account_code
    AND i.asset_id = sqlc.arg(asset_id) AND i.entity_id = sqlc.arg(entity_id)
WHERE l.type_code = sqlc.arg(type_code)
ORDER BY l.leg;

-- The internal accounts whose code starts with the prefix.
-- name: InternalAccounts :many
SELECT code, asset_id, entity_id, ledger_account_id FROM internal_accounts
WHERE starts_with(code, sqlc.arg(prefix)::text) ORDER BY code, asset_id, entity_id;

-- The internal accounts the rules name that an entity the Ledger has lacks
-- in an active asset.
-- name: Missing :many
SELECT e.entity_id::uuid AS entity_id, a.asset_id::uuid AS asset_id, r.code, r.normal_side
FROM entities e
CROSS JOIN assets a
JOIN internal_account_codes r ON r.code IN (SELECT internal_account_code FROM posting_rule_legs)
WHERE e.entity_id IS NOT NULL AND a.status = 'active'
  AND NOT EXISTS (SELECT 1 FROM internal_accounts i
                  WHERE i.code = r.code AND i.asset_id = a.asset_id AND i.entity_id = e.entity_id)
ORDER BY 1, 2, 3;
