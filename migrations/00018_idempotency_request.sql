-- +goose Up
-- An Idempotency-Key belongs to one request. Each row made from a retried
-- write keeps the SHA-256 of that request, so the same key sent with
-- different details is refused instead of answered with the first result.
-- Rows written before this have no fingerprint and replay as before.
ALTER TABLE billing.orders ADD COLUMN request_hash bytea;
ALTER TABLE engagement.leads ADD COLUMN request_hash bytea;
ALTER TABLE support.tickets ADD COLUMN request_hash bytea;

-- +goose Down
ALTER TABLE support.tickets DROP COLUMN request_hash;
ALTER TABLE engagement.leads DROP COLUMN request_hash;
ALTER TABLE billing.orders DROP COLUMN request_hash;
