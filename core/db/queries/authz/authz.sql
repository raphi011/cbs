-- name: Get :one
SELECT r.tenant_id, r.role, r.all_entities,
       ARRAY(SELECT e.entity_id FROM staff_entities e WHERE e.subject = r.subject ORDER BY 1)::uuid[] AS entities
FROM staff_roles r WHERE r.subject = $1;

-- name: Set :exec
INSERT INTO staff_roles (subject, tenant_id, role, all_entities) VALUES ($1, $2, $3, $4)
ON CONFLICT (subject) DO UPDATE SET tenant_id = EXCLUDED.tenant_id, role = EXCLUDED.role, all_entities = EXCLUDED.all_entities;

-- The subject's entities become exactly the given ones.
-- name: SetEntities :exec
WITH gone AS (
    DELETE FROM staff_entities WHERE subject = sqlc.arg(subject) AND entity_id <> ALL (sqlc.arg(entities)::uuid[])
)
INSERT INTO staff_entities (subject, entity_id)
SELECT sqlc.arg(subject), unnest(sqlc.arg(entities)::uuid[])
ON CONFLICT DO NOTHING;
