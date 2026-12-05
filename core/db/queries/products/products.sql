-- name: InsertProduct :exec
INSERT INTO products (tenant_id, product_id, entity_id, code, kind) VALUES ($1, $2, $3, $4, $5);

-- name: InsertVersion :exec
INSERT INTO product_versions (tenant_id, product_id, version, asset_id, created_at,
                              calendar_id, monthly_fee, fee_insufficient_funds, owner_kinds)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: LatestVersion :one
SELECT p.product_id, p.code, p.kind, v.version, v.asset_id, p.entity_id, v.owner_kinds
FROM products p
JOIN product_versions v USING (tenant_id, product_id)
WHERE p.entity_id = $1 AND p.code = $2
ORDER BY v.version DESC
LIMIT 1;

-- name: Code :one
SELECT code FROM products WHERE product_id = $1;

-- name: Terms :one
SELECT calendar_id, monthly_fee, fee_insufficient_funds FROM product_versions WHERE product_id = $1 AND version = $2;

-- name: Entity :one
SELECT entity_id FROM products WHERE product_id = $1;

-- name: InsertSigningClause :exec
INSERT INTO product_signing_clauses (tenant_id, product_id, version, clause, classes, signers, amount_limit)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: SigningClauses :many
SELECT classes, signers, amount_limit FROM product_signing_clauses WHERE product_id = $1 AND version = $2 ORDER BY clause;
