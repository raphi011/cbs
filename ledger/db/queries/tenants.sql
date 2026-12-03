-- name: ListActiveTenants :many
SELECT tenant_id FROM tenants WHERE status = 'active' ORDER BY tenant_id;
