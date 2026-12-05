-- name: InsertEndpoint :exec
INSERT INTO webhook_endpoints (tenant_id, endpoint_id, url, restricted, key_id, public_key, signing_key)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: ListEndpoints :many
SELECT * FROM webhook_endpoints WHERE tenant_id = $1 ORDER BY endpoint_id;

-- name: GetEndpoint :one
SELECT * FROM webhook_endpoints WHERE tenant_id = $1 AND endpoint_id = $2;

-- name: ActiveEndpoints :many
SELECT endpoint_id FROM webhook_endpoints
WHERE tenant_id = $1 AND restricted = $2 AND status = 'active' ORDER BY endpoint_id;

-- name: DisableEndpoint :execrows
UPDATE webhook_endpoints SET status = 'disabled' WHERE tenant_id = $1 AND endpoint_id = $2 AND status = 'active';

-- What a disabled endpoint was still owed is dropped with its events.
-- name: DeleteOpenDeliveries :execrows
DELETE FROM webhook_deliveries WHERE tenant_id = $1 AND endpoint_id = $2 AND status <> 'delivered';

-- The stream lock puts in order who adds to a stream, who finishes its
-- head and who replays it. It is held to the end of the transaction.
-- name: LockStream :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(tenant_id)::uuid::text || ':webhook:' || sqlc.arg(endpoint_id)::uuid::text || ':' || sqlc.arg(stream_key)::text, 0));

-- An event that is read again from the topic is not a second delivery.
-- name: InsertDelivery :execrows
INSERT INTO webhook_deliveries (tenant_id, endpoint_id, event_id, stream_key, event_type, event)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (tenant_id, endpoint_id, event_id) DO NOTHING;

-- name: GetDelivery :one
SELECT * FROM webhook_deliveries WHERE tenant_id = $1 AND endpoint_id = $2 AND event_id = $3;

-- The head of a stream: its oldest event that is not delivered.
-- name: Head :one
SELECT event_id, status FROM webhook_deliveries
WHERE tenant_id = $1 AND endpoint_id = $2 AND stream_key = $3 AND status <> 'delivered'
ORDER BY position LIMIT 1;

-- name: MarkDelivered :execrows
UPDATE webhook_deliveries SET status = 'delivered', delivered_at = now(), event = NULL, last_error = NULL
WHERE tenant_id = $1 AND endpoint_id = $2 AND event_id = $3 AND status = 'pending';

-- name: RecordFailure :one
UPDATE webhook_deliveries
SET attempts = attempts + 1, last_error = sqlc.arg(error)::text,
    status = CASE WHEN attempts + 1 >= sqlc.arg(max_attempts)::integer THEN 'parked' ELSE 'pending' END
WHERE tenant_id = $1 AND endpoint_id = $2 AND event_id = $3 AND status = 'pending'
RETURNING attempts, status;

-- name: Unpark :execrows
UPDATE webhook_deliveries SET status = 'pending', attempts = 0
WHERE tenant_id = $1 AND endpoint_id = $2 AND stream_key = $3 AND status = 'parked';

-- The parked streams of a tenant, with how many events wait behind each.
-- name: ListParked :many
SELECT d.endpoint_id, d.stream_key, d.event_id, d.event_type, d.attempts, d.last_error, d.received_at,
       (SELECT count(*) FROM webhook_deliveries w
        WHERE w.tenant_id = d.tenant_id AND w.endpoint_id = d.endpoint_id AND w.stream_key = d.stream_key
          AND w.status = 'pending') AS waiting
FROM webhook_deliveries d
WHERE d.tenant_id = $1 AND d.status = 'parked'
ORDER BY d.position;
