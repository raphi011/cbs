-- +goose Up

-- River's schema, version 8: its own migration SQL, unchanged.
-- Checked by TestRiverSchema.
-- +goose StatementBegin
-- No-op. Postgres sequences already prevent automatically generated job IDs
-- from being reused.
SELECT 1;
-- +goose StatementEnd
