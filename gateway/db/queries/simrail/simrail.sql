-- name: InsertPayment :execrows
INSERT INTO simrail_payments (tenant_id, ref, direction, status, amount, identifier_type, identifier, counterparty_name, reference_text, account_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT DO NOTHING;

-- name: GetPayment :one
SELECT * FROM simrail_payments WHERE tenant_id = $1 AND ref = $2;

-- Moves a payment on from the status its step read. The personal fields go
-- with the first status that needs them no more: the capture sends them.
-- name: Advance :execrows
UPDATE simrail_payments SET
    status = sqlc.arg(status),
    reason = sqlc.arg(reason),
    account_id = CASE WHEN sqlc.arg(status) IN ('rejected', 'refused') THEN NULL
                      ELSE coalesce(sqlc.narg(account_id), account_id) END,
    hold_id = coalesce(sqlc.narg(hold_id), hold_id),
    suspense_item_id = coalesce(sqlc.narg(suspense_item_id), suspense_item_id),
    identifier = CASE WHEN sqlc.arg(status) IN ('held', 'capturing') THEN identifier END,
    counterparty_name = CASE WHEN sqlc.arg(status) IN ('held', 'capturing') THEN counterparty_name END,
    reference_text = CASE WHEN sqlc.arg(status) IN ('held', 'capturing') THEN reference_text END,
    updated_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND ref = sqlc.arg(ref) AND status = sqlc.arg(from_status);

-- Records what the first step decided before it asks Core, in place of the
-- decision the step read: none, or an account whose booking Core refused.
-- name: Decide :execrows
UPDATE simrail_payments SET
    account_id = sqlc.narg(account_id),
    suspense_reason = sqlc.narg(suspense_reason),
    updated_at = now()
WHERE tenant_id = sqlc.arg(tenant_id) AND ref = sqlc.arg(ref) AND status = sqlc.arg(status)
  AND account_id IS NOT DISTINCT FROM sqlc.narg(from_account_id)::uuid AND suspense_reason IS NULL;

-- name: InsertLeg :exec
INSERT INTO simrail_legs (tenant_id, ref, step, direction, amount) VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING;

-- name: InsertCycle :execrows
INSERT INTO simrail_cycles (tenant_id, cycle) VALUES ($1, $2) ON CONFLICT DO NOTHING;

-- name: TakeLegs :exec
UPDATE simrail_legs SET cycle = $2 WHERE tenant_id = $1 AND cycle IS NULL;

-- name: CycleTotals :many
SELECT direction, sum(amount)::numeric(38, 0) AS total FROM simrail_legs WHERE tenant_id = $1 AND cycle = $2 GROUP BY direction;
