-- name: Current :one
SELECT * FROM hook_policies WHERE type_code = $1 ORDER BY version DESC LIMIT 1;

-- name: Get :one
SELECT * FROM hook_policies WHERE type_code = $1 AND version = $2;

-- The next version of the type code. Two at once: the second fails on the
-- key, and its Approve can be sent again.
-- name: Set :exec
INSERT INTO hook_policies (tenant_id, type_code, version, mode, timeout_ms, veto_action, divert_type_code, approval_id, set_at)
SELECT sqlc.arg(tenant_id), sqlc.arg(type_code),
    (SELECT coalesce(max(version), 0) + 1 FROM hook_policies WHERE type_code = sqlc.arg(type_code)),
    sqlc.arg(mode), sqlc.arg(timeout_ms), sqlc.arg(veto_action), sqlc.narg(divert_type_code), sqlc.arg(approval_id), sqlc.arg(set_at);

-- name: Decided :one
SELECT * FROM hook_decisions WHERE intent_id = $1;

-- name: Record :exec
INSERT INTO hook_decisions (tenant_id, intent_id, idempotency_key, type_code, policy_version, outcome, reason, reference, decided_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- The policy of every type code that has one, off included.
-- name: Policies :many
SELECT DISTINCT ON (type_code) * FROM hook_policies ORDER BY type_code, version DESC;

-- The newest decisions, of one account if account_id is set, and of
-- accounts of the given entities if any are. The intent says which command
-- and account the decision is about: a hooked command is on an account.
-- name: Decisions :many
SELECT d.*, i.command_type, i.account_id
FROM hook_decisions d
JOIN intents i USING (tenant_id, intent_id)
LEFT JOIN account_ledger_accounts l ON l.tenant_id = i.tenant_id AND l.account_id = i.account_id AND l.role = 'main'
WHERE (sqlc.narg(account_id)::uuid IS NULL OR i.account_id = sqlc.narg(account_id))
  AND (sqlc.narg(entities)::uuid[] IS NULL OR l.entity_id = ANY (sqlc.narg(entities)::uuid[]))
ORDER BY d.decided_at DESC, d.intent_id DESC LIMIT 100;
