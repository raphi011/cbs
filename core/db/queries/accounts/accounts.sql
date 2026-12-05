-- name: InsertAccount :exec
INSERT INTO accounts (tenant_id, account_id, product_id, product_version, status, opened_at)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: InsertLedgerAccount :exec
INSERT INTO account_ledger_accounts (tenant_id, account_id, role, ledger_account_id, asset_id, entity_id)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: InsertState :exec
INSERT INTO account_state_history (tenant_id, account_id, seq, status, actor, idempotency_key, changed_at)
SELECT sqlc.arg(tenant_id), sqlc.arg(account_id), coalesce(max(h.seq), 0) + 1,
       sqlc.arg(status), sqlc.arg(actor), sqlc.arg(idempotency_key), sqlc.arg(changed_at)
FROM account_state_history h
WHERE h.account_id = sqlc.arg(account_id);

-- name: GetAccount :one
SELECT a.account_id, a.product_id, a.product_version, a.status, a.opened_at,
       a.block_debits, a.block_credits, a.credit_limit, a.freeze_hold_id,
       l.ledger_account_id, l.asset_id, l.entity_id
FROM accounts a
JOIN account_ledger_accounts l USING (tenant_id, account_id)
WHERE a.account_id = $1 AND l.role = 'main';

-- An account that is still opening has no main ledger account and is left out.
-- Of the given entities; of every entity if there are none given.
-- name: ListNewest :many
SELECT a.account_id, a.product_id, a.product_version, a.status, a.opened_at,
       a.block_debits, a.block_credits, a.credit_limit, a.freeze_hold_id,
       l.ledger_account_id, l.asset_id, l.entity_id
FROM accounts a
JOIN account_ledger_accounts l USING (tenant_id, account_id)
WHERE l.role = 'main'
  AND (sqlc.narg(entities)::uuid[] IS NULL OR l.entity_id = ANY (sqlc.narg(entities)::uuid[]))
ORDER BY a.opened_at DESC, a.account_id DESC
LIMIT sqlc.arg(max);

-- name: LockAccount :one
SELECT a.account_id, a.product_id, a.product_version, a.status, a.opened_at,
       a.block_debits, a.block_credits, a.credit_limit, a.freeze_hold_id,
       l.ledger_account_id, l.asset_id, l.entity_id
FROM accounts a
JOIN account_ledger_accounts l USING (tenant_id, account_id)
WHERE a.account_id = $1 AND l.role = 'main'
FOR UPDATE OF a;

-- name: SetStatus :exec
UPDATE accounts SET status = $2 WHERE account_id = $1;

-- name: SetConstraints :exec
UPDATE accounts SET block_debits = $2, block_credits = $3, credit_limit = $4, freeze_hold_id = $5 WHERE account_id = $1;

-- name: Activate :execrows
UPDATE accounts SET status = 'active' WHERE account_id = $1 AND status = 'pending';

-- name: ListClosing :many
SELECT account_id FROM accounts WHERE status = 'closing' ORDER BY account_id;

-- name: StatusDates :one
-- The days, in a zone, on which the account first became active and closing.
SELECT (min(changed_at) FILTER (WHERE status = 'active') AT TIME ZONE sqlc.arg(zone)::text)::date AS active_from,
       (min(changed_at) FILTER (WHERE status = 'closing') AT TIME ZONE sqlc.arg(zone)::text)::date AS closing_on
FROM account_state_history
WHERE account_id = sqlc.arg(account_id);

-- name: ProductOf :one
SELECT product_id FROM accounts WHERE account_id = $1;
