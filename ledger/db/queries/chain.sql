-- A page of an account's chain, each posting with its transaction. The join
-- on booked_at keeps it within one partition per row.
-- name: ListChainPostings :many
SELECT sqlc.embed(p), sqlc.embed(t)
FROM postings p
JOIN transactions t ON t.tenant_id = p.tenant_id AND t.transaction_id = p.transaction_id AND t.booked_at = p.booked_at
WHERE p.account_id = $1 AND p.seq > sqlc.arg(after_seq) AND p.seq <= sqlc.arg(to_seq)
ORDER BY p.seq
LIMIT $2;

-- name: ListTransactionPII :many
SELECT * FROM transaction_pii WHERE transaction_id = ANY(sqlc.arg(transaction_ids)::uuid[]);

-- The manifest of a root: one statement, so one snapshot of all accounts.
-- name: ListChainHeads :many
SELECT account_id, last_seq, last_hash FROM balances ORDER BY account_id;

-- name: InsertChainRoot :exec
INSERT INTO chain_roots (tenant_id, root_id, cut_at, root_hash, signature, key_id) VALUES ($1, $2, $3, $4, $5, $6);
