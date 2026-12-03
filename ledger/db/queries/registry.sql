-- name: InsertCalendar :exec
INSERT INTO calendars (tenant_id, calendar_id, current_business_date) VALUES ($1, $2, $3);

-- name: InsertAsset :exec
INSERT INTO assets (tenant_id, asset_id, code, class, scale, rounding, min_unit, calendar_id, status)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'active');

-- name: SetAssetStatus :execrows
UPDATE assets SET status = $2 WHERE asset_id = $1;

-- Shared lock: the status cannot change before the caller commits.
-- name: GetAssetStatusForShare :one
SELECT status FROM assets WHERE asset_id = $1 FOR SHARE;

-- name: InsertEntity :exec
INSERT INTO entities (tenant_id, entity_id, code) VALUES ($1, $2, $3);

-- name: InsertMetadataField :exec
INSERT INTO metadata_fields (tenant_id, field, type, classification) VALUES ($1, $2, $3, $4);

-- name: GetMetadataFields :many
SELECT * FROM metadata_fields WHERE field = ANY(sqlc.arg(fields)::text[]);

-- name: InsertAccount :exec
INSERT INTO accounts (tenant_id, account_id, entity_id, asset_id, checked, status, created_at)
VALUES ($1, $2, $3, $4, $5, 'open', $6);

-- name: InsertBalance :exec
INSERT INTO balances (tenant_id, account_id) VALUES ($1, $2);
