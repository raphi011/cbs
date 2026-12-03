-- name: Insert :exec
INSERT INTO calendars (tenant_id, calendar_id, cut_off, zone, weekdays, current_business_date)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: List :many
SELECT * FROM calendars ORDER BY calendar_id;

-- name: Lock :one
SELECT * FROM calendars WHERE calendar_id = $1 FOR UPDATE;

-- name: Advance :execrows
UPDATE calendars SET current_business_date = sqlc.arg(next), closed_at = sqlc.arg(closed_at)
WHERE calendar_id = sqlc.arg(calendar_id) AND current_business_date = sqlc.arg(closed);

-- name: SetDay :exec
INSERT INTO calendar_days (tenant_id, calendar_id, day, business) VALUES ($1, $2, $3, $4)
ON CONFLICT (tenant_id, calendar_id, day) DO UPDATE SET business = EXCLUDED.business;

-- name: DaysAfter :many
SELECT day, business FROM calendar_days WHERE calendar_id = $1 AND day > $2 ORDER BY day;

-- name: Get :one
SELECT * FROM calendars WHERE calendar_id = $1;
