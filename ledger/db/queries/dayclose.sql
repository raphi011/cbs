-- The calendar lock is an advisory lock, shared for posting and hold commands
-- and exclusive here. A row lock would not do: PostgreSQL grants FOR SHARE
-- past a waiting FOR UPDATE, so a steady stream of postings starves the
-- close. Advisory locks queue in order.
-- name: LockCalendarForClose :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(tenant_id)::uuid::text || ':calendar:' || sqlc.arg(calendar_id)::uuid::text, 0));

-- Read only after LockCalendarForClose.
-- name: GetBusinessDate :one
SELECT current_business_date FROM calendars WHERE calendar_id = $1;

-- name: InsertDayClose :exec
INSERT INTO day_closes (tenant_id, calendar_id, business_date, next_business_date, closed_at)
VALUES ($1, $2, $3, $4, $5);

-- name: SetBusinessDate :exec
UPDATE calendars SET current_business_date = $2 WHERE calendar_id = $1;
