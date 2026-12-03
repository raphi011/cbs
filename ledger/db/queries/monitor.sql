-- Invariant 1 per transaction: debits equal credits per entity and asset.
-- name: ListUnbalancedTransactions :many
SELECT transaction_id, entity_id, asset_id
FROM postings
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
