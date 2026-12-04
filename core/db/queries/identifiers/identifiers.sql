-- name: CreateRange :exec
INSERT INTO number_ranges (tenant_id, entity_id, country, bank_code, account_digits) VALUES ($1, $2, $3, $4, $5);

-- The next number of the entity's range. No row: the entity has no range,
-- or it is used up.
-- name: NextNumber :one
UPDATE number_ranges SET next_number = next_number + 1
WHERE entity_id = $1 AND next_number < 10 ^ account_digits
RETURNING country, bank_code, account_digits, (next_number - 1)::bigint AS number;

-- name: Insert :execrows
INSERT INTO identifiers (tenant_id, type, value, account_id, status) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT DO NOTHING;

-- name: InsertHistory :exec
INSERT INTO identifier_history (tenant_id, type, value, seq, account_id, status, actor, idempotency_key, changed_at)
SELECT sqlc.arg(tenant_id), sqlc.arg(type), sqlc.arg(value), coalesce(max(h.seq), 0) + 1,
       sqlc.narg(account_id), sqlc.arg(status), sqlc.arg(actor), sqlc.arg(idempotency_key), sqlc.arg(changed_at)
FROM identifier_history h
WHERE h.type = sqlc.arg(type) AND h.value = sqlc.arg(value);

-- name: Get :one
SELECT * FROM identifiers WHERE type = $1 AND value = $2;

-- name: Lock :one
SELECT * FROM identifiers WHERE type = $1 AND value = $2 FOR UPDATE;

-- name: Set :exec
UPDATE identifiers SET account_id = $3, status = $4 WHERE type = $1 AND value = $2;

-- name: Activate :many
UPDATE identifiers SET status = 'active' WHERE account_id = $1 AND status = 'reserved'
RETURNING *;

-- The identifiers of the account that were not retired yet, each with the
-- status it had.
-- name: RetireAll :many
UPDATE identifiers i SET status = 'retired'
FROM identifiers was
WHERE was.tenant_id = i.tenant_id AND was.type = i.type AND was.value = i.value
  AND i.account_id = $1 AND i.status <> 'retired'
RETURNING i.type, i.value, i.account_id, was.status;

-- name: List :many
SELECT * FROM identifiers WHERE account_id = $1 ORDER BY type, value;

-- name: History :many
SELECT seq, account_id, status, actor, changed_at FROM identifier_history
WHERE type = $1 AND value = $2 ORDER BY seq;
