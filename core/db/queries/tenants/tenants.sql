-- name: Status :one
SELECT status FROM tenants WHERE tenant_id = $1;

-- name: ListActive :many
SELECT tenant_id FROM tenants WHERE status = 'active' ORDER BY tenant_id;

-- name: Create :exec
INSERT INTO tenants (tenant_id, status) VALUES ($1, 'active') ON CONFLICT DO NOTHING;
