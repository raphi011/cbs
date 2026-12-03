-- +goose Up

-- The account a rejection is about: the one that lacks the funds, is
-- blocked, closed or not found. NULL for an accepted command and for a
-- rejection that names no account. The relay publishes transaction.rejected
-- to that account's stream.
ALTER TABLE commands ADD COLUMN account_id uuid;
