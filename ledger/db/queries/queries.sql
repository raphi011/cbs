-- name: GetBalances :many
SELECT * FROM balances WHERE account_id = ANY(sqlc.arg(account_ids)::uuid[]) ORDER BY account_id;

-- A posting and its transaction share booked_at, which prunes the join to
-- one partition of transactions.
-- name: ListPostings :many
SELECT sqlc.embed(p), t.type_code, t.reverses_transaction_id, t.hold_id, t.metadata
FROM postings p
JOIN transactions t ON t.tenant_id = p.tenant_id AND t.transaction_id = p.transaction_id AND t.booked_at = p.booked_at
WHERE p.account_id = $1 AND p.seq < sqlc.arg(before_seq) ORDER BY p.seq DESC LIMIT $2;

-- booked_from is the millisecond in the transaction's UUIDv7; the range
-- prunes the scan to one partition.
-- name: GetTransaction :one
SELECT * FROM transactions
WHERE transaction_id = $1
  AND booked_at >= sqlc.arg(booked_from)::timestamptz
  AND booked_at < sqlc.arg(booked_from)::timestamptz + interval '1 millisecond';

-- name: ListTransactionPostings :many
SELECT * FROM postings
WHERE transaction_id = $1
  AND booked_at >= sqlc.arg(booked_from)::timestamptz
  AND booked_at < sqlc.arg(booked_from)::timestamptz + interval '1 millisecond'
ORDER BY account_id, seq;
