-- name: List :many
SELECT * FROM fee_charges WHERE account_id = $1 ORDER BY period;

-- name: Begin :one
-- A step of one fee: the row of a new period, or more waived of an old one,
-- and the command whose posting is on its way.
INSERT INTO fee_charges (tenant_id, account_id, period, product_version, monthly_fee, days, days_in_period,
                         insufficient_funds, amount, waived, pending_key, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (tenant_id, account_id, period) DO UPDATE
SET waived = fee_charges.waived + excluded.waived, pending_key = excluded.pending_key
RETURNING *;

-- name: Settle :one
-- The Ledger answered the command: what it booked is charged. A fee that is
-- charged partially has its rest waived with the first booking.
UPDATE fee_charges
SET charged = charged + sqlc.arg(booked)::numeric,
    waived = CASE WHEN sqlc.arg(booked)::numeric > 0 AND insufficient_funds = 'partial'
                  THEN amount - charged - sqlc.arg(booked)::numeric ELSE waived END,
    pending_key = NULL
WHERE account_id = sqlc.arg(account_id) AND pending_key = sqlc.arg(key)::text
RETURNING *;

-- name: Due :many
-- The accounts that may owe a fee now: one of a product with a fee, active
-- since before the month of its calendar's business date, or closing, with
-- no charge for the last month it owes; and a closing one with an open
-- amount. It reads what other modules own and decides nothing: the command
-- does.
SELECT a.account_id
FROM accounts a
JOIN product_versions v ON v.tenant_id = a.tenant_id AND v.product_id = a.product_id AND v.version = a.product_version
JOIN calendars c ON c.tenant_id = v.tenant_id AND c.calendar_id = v.calendar_id
JOIN LATERAL (
    SELECT (min(h.changed_at) FILTER (WHERE h.status = 'active') AT TIME ZONE c.zone)::date AS active_from,
           (min(h.changed_at) FILTER (WHERE h.status = 'closing') AT TIME ZONE c.zone)::date AS closing_on
    FROM account_state_history h
    WHERE h.tenant_id = a.tenant_id AND h.account_id = a.account_id
) d ON true
JOIN LATERAL (
    SELECT CASE WHEN a.status = 'closing' THEN d.closing_on
                ELSE (date_trunc('month', c.current_business_date) - interval '1 day')::date END AS through
) t ON true
WHERE v.monthly_fee > 0 AND a.status IN ('active', 'closing') AND d.active_from <= t.through
  AND (NOT EXISTS (SELECT 1 FROM fee_charges f
                   WHERE f.tenant_id = a.tenant_id AND f.account_id = a.account_id
                     AND f.period = date_trunc('month', t.through)::date)
       OR a.status = 'closing' AND EXISTS (SELECT 1 FROM fee_charges f
                   WHERE f.tenant_id = a.tenant_id AND f.account_id = a.account_id
                     AND f.charged + f.waived < f.amount))
ORDER BY a.account_id;
