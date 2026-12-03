-- name: GetBalances :many
SELECT * FROM balances WHERE account_id = ANY(sqlc.arg(account_ids)::uuid[]) ORDER BY account_id;

-- name: ListPostings :many
SELECT * FROM postings WHERE account_id = $1 AND seq < sqlc.arg(before_seq) ORDER BY seq DESC LIMIT $2;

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
