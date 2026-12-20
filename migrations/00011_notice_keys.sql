-- REL-01: plan notices are sent exactly once, even when a job or webhook is
-- retried. The mark is written in the same transaction that queues the
-- notification, so a retry finds it and sends nothing again.

-- +goose Up
-- The last plan reminder sent, as "<end date>:<days before>".
ALTER TABLE billing.entitlements ADD COLUMN reminded_for text;
-- The IST day a "renewal payment failed" notice was last sent (BR-15).
ALTER TABLE billing.entitlements ADD COLUMN renewal_notice_on date;

-- +goose Down
ALTER TABLE billing.entitlements DROP COLUMN renewal_notice_on;
ALTER TABLE billing.entitlements DROP COLUMN reminded_for;
