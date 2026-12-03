-- name: Get :one
SELECT tenant_id, role FROM staff_roles WHERE subject = $1;

-- name: Set :exec
INSERT INTO staff_roles (subject, tenant_id, role) VALUES ($1, $2, $3)
ON CONFLICT (subject) DO UPDATE SET tenant_id = EXCLUDED.tenant_id, role = EXCLUDED.role;
