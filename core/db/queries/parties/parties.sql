-- No row: the party is known as the other kind. Its row is locked either way.
-- name: Put :one
INSERT INTO parties (tenant_id, party_id, kind, status) VALUES ($1, $2, $3, $4)
ON CONFLICT (tenant_id, party_id) DO UPDATE SET status = excluded.status WHERE parties.kind = excluded.kind
RETURNING party_id;

-- name: Kind :one
SELECT kind FROM parties WHERE party_id = $1;

-- name: LockStatus :one
SELECT status FROM parties WHERE party_id = $1 FOR UPDATE;

-- name: SetRole :exec
INSERT INTO party_roles (tenant_id, account_id, party_id, role) VALUES ($1, $2, $3, $4)
ON CONFLICT (tenant_id, account_id, party_id) DO UPDATE SET role = excluded.role;

-- name: RemoveRole :exec
DELETE FROM party_roles WHERE account_id = $1 AND party_id = $2;

-- name: Roles :many
SELECT r.party_id, r.role, p.status, p.kind
FROM party_roles r
JOIN parties p USING (tenant_id, party_id)
WHERE r.account_id = $1
ORDER BY r.party_id;

-- name: OwnedAccounts :many
SELECT account_id FROM party_roles WHERE party_id = $1 AND role = 'owner' ORDER BY account_id;
