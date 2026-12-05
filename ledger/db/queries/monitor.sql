-- Invariant 1 per transaction: debits equal credits per entity and asset.
-- since bounds the scan to the partitions of the window.
-- name: ListUnbalancedTransactions :many
SELECT transaction_id, entity_id, asset_id
FROM postings
WHERE booked_at >= sqlc.arg(since)::timestamptz
GROUP BY transaction_id, entity_id, asset_id
HAVING sum(CASE direction WHEN 'D' THEN -amount ELSE amount END) <> 0
LIMIT 10;

-- Invariant 1 over the books: balances sum to zero per entity and asset.
-- name: ListUnbalancedBooks :many
SELECT a.entity_id, a.asset_id
FROM balances b
JOIN accounts a ON a.tenant_id = b.tenant_id AND a.account_id = b.account_id
GROUP BY a.entity_id, a.asset_id
HAVING sum(b.booked) <> 0
LIMIT 10;

-- shortcut: sorts every account of the tenant; use TABLESAMPLE or an id
-- range when a tenant has more accounts than a replica sorts in a second.
-- name: SampleAccounts :many
SELECT account_id FROM balances ORDER BY random() LIMIT $1;

-- Accounts whose pending_debit, reserved or pending_credit is not the sum of
-- their open holds of its kinds.
-- name: ListHoldSumMismatches :many
SELECT b.account_id
FROM balances b
LEFT JOIN (
    SELECT tenant_id, account_id,
        coalesce(sum(amount) FILTER (WHERE hold_kind = 'authorisation'), 0) AS pending_debit,
        coalesce(sum(amount) FILTER (WHERE hold_kind NOT IN ('authorisation', 'incoming')), 0) AS reserved,
        coalesce(sum(amount) FILTER (WHERE hold_kind = 'incoming'), 0) AS pending_credit
    FROM open_holds
    GROUP BY tenant_id, account_id
) h ON h.tenant_id = b.tenant_id AND h.account_id = b.account_id
WHERE b.account_id = ANY(sqlc.arg(account_ids)::uuid[])
  AND (b.pending_debit <> coalesce(h.pending_debit, 0) OR b.reserved <> coalesce(h.reserved, 0)
       OR b.pending_credit <> coalesce(h.pending_credit, 0));

-- Open holds whose row is not what their newest event says, or whose stream
-- has ended.
-- name: ListOpenHoldMismatches :many
SELECT h.hold_id
FROM open_holds h
WHERE h.account_id = ANY(sqlc.arg(account_ids)::uuid[])
  AND NOT EXISTS (
    SELECT 1 FROM hold_events e
    WHERE e.tenant_id = h.tenant_id AND e.hold_id = h.hold_id AND e.event_seq = h.last_event_seq
      AND e.amount_after = h.amount AND e.account_id = h.account_id AND e.hold_kind = h.hold_kind
      AND e.event NOT IN ('released', 'expired')
      AND NOT EXISTS (
        SELECT 1 FROM hold_events later
        WHERE later.tenant_id = e.tenant_id AND later.hold_id = e.hold_id AND later.event_seq > e.event_seq));

-- name: RelationExists :one
SELECT (to_regclass(sqlc.arg(name)::text) IS NOT NULL)::boolean AS present;
