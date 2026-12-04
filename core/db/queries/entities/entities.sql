-- name: Begin :execrows
INSERT INTO entities (tenant_id, code, name, country, functional_currency, bank_code, account_digits, status)
VALUES ($1, $2, $3, $4, $5, $6, $7, 'creating') ON CONFLICT DO NOTHING;

-- name: Created :exec
UPDATE entities SET entity_id = $2 WHERE code = $1 AND entity_id IS NULL;

-- name: Create :exec
INSERT INTO entities (tenant_id, code, entity_id, name, country, functional_currency, bank_code, account_digits, status)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'active');

-- name: ByCode :one
SELECT code, entity_id, name, country, functional_currency, bank_code, account_digits, status FROM entities WHERE code = $1;

-- name: List :many
SELECT code, entity_id, name, country, functional_currency, bank_code, account_digits, status FROM entities ORDER BY code;

-- The entities the Ledger has that are not active yet.
-- name: Unfinished :many
SELECT entity_id::uuid FROM entities WHERE status = 'creating' AND entity_id IS NOT NULL ORDER BY 1;

-- name: Activate :exec
UPDATE entities SET status = 'active' WHERE entity_id = $1 AND status = 'creating';

-- name: BankCodeTaken :one
SELECT EXISTS (SELECT 1 FROM entities WHERE country = $1 AND bank_code = $2);
