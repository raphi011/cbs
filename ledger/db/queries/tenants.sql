-- name: ListActiveTenants :many
SELECT tenant_id FROM tenants WHERE status = 'active' ORDER BY tenant_id;

-- name: CreateTenant :exec
INSERT INTO tenants (tenant_id, status) VALUES ($1, 'active');
