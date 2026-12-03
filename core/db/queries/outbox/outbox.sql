-- name: NextSeq :one
INSERT INTO outbox_sequences (tenant_id, aggregate_id, last_seq)
VALUES ($1, $2, 1)
ON CONFLICT (tenant_id, aggregate_id) DO UPDATE SET last_seq = outbox_sequences.last_seq + 1
RETURNING last_seq;

-- name: Insert :exec
INSERT INTO outbox (tenant_id, occurred_at, event_id, event_type, aggregate_id, seq, event)
VALUES ($1, $2, $3, $4, $5, $6, $7);
