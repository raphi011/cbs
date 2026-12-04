-- name: Begin :execrows
INSERT INTO assets (tenant_id, code, scale, status) VALUES ($1, $2, $3, 'adding') ON CONFLICT DO NOTHING;

-- name: Added :exec
UPDATE assets SET asset_id = $2, status = 'active' WHERE code = $1 AND status = 'adding';

-- name: Create :exec
INSERT INTO assets (tenant_id, code, asset_id, scale, status) VALUES ($1, $2, $3, $4, 'active');

-- name: Lock :one
SELECT code, status FROM assets WHERE asset_id = $1 FOR UPDATE;

-- name: SetStatus :exec
UPDATE assets SET status = $2 WHERE asset_id = $1;

-- name: Status :one
SELECT status FROM assets WHERE asset_id = $1;

-- name: Active :one
SELECT EXISTS (SELECT 1 FROM assets WHERE code = $1 AND status = 'active');

-- An asset the Ledger has, whatever its status.
-- name: ByCode :one
SELECT asset_id::uuid FROM assets WHERE code = $1 AND asset_id IS NOT NULL;

-- name: Code :one
SELECT code FROM assets WHERE asset_id = $1;

-- The assets the Ledger has, by code.
-- name: List :many
SELECT asset_id::uuid, code, scale, status FROM assets WHERE asset_id IS NOT NULL ORDER BY code;
