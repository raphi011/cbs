-- All of these run under the account's balance lock.

-- name: SetAccountConstraints :exec
UPDATE accounts
SET block_debits = $2, block_credits = $3, type_code_allowlist = $4, sweep_hold_id = $5
WHERE account_id = $1;

-- name: SetCreditLimit :exec
UPDATE balances SET credit_limit = $2 WHERE account_id = $1;

-- name: ClearSweepHold :exec
UPDATE accounts SET sweep_hold_id = NULL WHERE account_id = $1;

-- name: CloseAccount :exec
UPDATE accounts SET status = 'closed' WHERE account_id = $1;

-- name: CountOpenHolds :one
SELECT count(*) FROM open_holds WHERE account_id = $1;
