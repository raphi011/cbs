-- name: InsertAccount :exec
INSERT INTO fraud_accounts (tenant_id, account_id, ledger_account_id) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING;

-- name: InsertPosting :exec
INSERT INTO fraud_postings (tenant_id, ledger_account_id, seq, direction, amount, counterparty, booked_at)
VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING;

-- The account's newest postings, newest first: one read by the primary key,
-- however long the account's history is.
-- name: RecentPostings :many
SELECT p.direction, p.amount, p.counterparty
FROM fraud_accounts a
JOIN fraud_postings p ON p.tenant_id = a.tenant_id AND p.ledger_account_id = a.ledger_account_id
WHERE a.tenant_id = $1 AND a.account_id = $2
ORDER BY p.seq DESC
LIMIT $3;

-- name: InsertDecision :exec
INSERT INTO fraud_decisions (tenant_id, decision_key, account_id, score, reasons, vetoed, reference, decided_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT DO NOTHING;

-- name: GetDecision :one
SELECT * FROM fraud_decisions WHERE tenant_id = $1 AND decision_key = $2;
