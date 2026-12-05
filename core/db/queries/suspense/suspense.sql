-- name: Begin :exec
INSERT INTO suspense_items (tenant_id, item_id, reason, asset_id, entity_id, amount, type_code, status,
    end_to_end_ref, answers_ref, counterparty_name, reference_text, identifier, opened_by, opened_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, 'opening', $8, $9, $10, $11, $12, $13, $14);

-- name: Opened :execrows
UPDATE suspense_items SET status = 'open', opened_tx = $2 WHERE item_id = $1 AND status = 'opening';

-- name: Failed :execrows
UPDATE suspense_items SET status = 'failed' WHERE item_id = $1 AND status = 'opening';

-- name: Get :one
SELECT * FROM suspense_items WHERE item_id = $1;

-- name: Lock :one
SELECT * FROM suspense_items WHERE item_id = $1 FOR UPDATE;

-- name: Clearing :execrows
UPDATE suspense_items SET status = 'clearing', resolution = $2, applied_account_id = $3
WHERE item_id = $1 AND status = 'open';

-- The Ledger refused the clearing: the item is open again.
-- name: Reopen :execrows
UPDATE suspense_items SET status = 'open', resolution = NULL, applied_account_id = NULL
WHERE item_id = $1 AND status = 'clearing';

-- name: Cleared :execrows
UPDATE suspense_items SET status = 'cleared', cleared_tx = $2, cleared_by = $3, cleared_at = $4
WHERE item_id = $1 AND status = 'clearing';

-- Of the given entities; of every entity if there are none given.
-- name: List :many
SELECT * FROM suspense_items
WHERE status = sqlc.arg(status)
  AND (sqlc.narg(entities)::uuid[] IS NULL OR entity_id = ANY (sqlc.narg(entities)::uuid[]))
ORDER BY opened_at, item_id LIMIT 100;

-- What is in suspense per reason, asset and entity: the control total of
-- the suspense accounts.
-- name: Totals :many
SELECT reason, asset_id, entity_id, sum(amount)::numeric(38, 0) AS amount
FROM suspense_items WHERE status IN ('open', 'clearing')
GROUP BY reason, asset_id, entity_id ORDER BY 1, 2, 3;
