-- name: Ensure :exec
INSERT INTO parties (tenant_id, party_id, status) VALUES ($1, $2, 'unverified') ON CONFLICT DO NOTHING;

-- name: SetStatus :exec
INSERT INTO parties (tenant_id, party_id, status) VALUES ($1, $2, $3)
ON CONFLICT (tenant_id, party_id) DO UPDATE SET status = excluded.status;

-- name: LockStatus :one
SELECT status FROM parties WHERE party_id = $1 FOR UPDATE;

-- name: SetRole :exec
INSERT INTO party_roles (tenant_id, account_id, party_id, role) VALUES ($1, $2, $3, $4)
ON CONFLICT (tenant_id, account_id, party_id) DO UPDATE SET role = excluded.role;

-- name: RemoveRole :exec
DELETE FROM party_roles WHERE account_id = $1 AND party_id = $2;

-- name: Roles :many
SELECT r.party_id, r.role, p.status
FROM party_roles r
JOIN parties p USING (tenant_id, party_id)
WHERE r.account_id = $1
ORDER BY r.party_id;

-- name: OwnedAccounts :many
SELECT account_id FROM party_roles WHERE party_id = $1 AND role = 'owner' ORDER BY account_id;
