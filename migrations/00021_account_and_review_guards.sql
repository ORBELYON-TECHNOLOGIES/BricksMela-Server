-- +goose Up
-- A block on an email or a number can now end. A ban blocks for good
-- (blocked_until stays empty). An account deleted while it is suspended
-- keeps its email and verified numbers blocked until the suspension would
-- have ended, so deleting the account and signing up again is no way out of
-- a suspension.
ALTER TABLE identity.blocked_identities ADD COLUMN blocked_until timestamptz;

-- A review that staff hid and its author then deleted. The row is kept,
-- without its text, so that a new review by the same tenant for the same
-- listing waits for staff instead of being shown at once.
ALTER TABLE engagement.reviews ADD COLUMN withdrawn_at timestamptz;

-- +goose Down
ALTER TABLE engagement.reviews DROP COLUMN withdrawn_at;
ALTER TABLE identity.blocked_identities DROP COLUMN blocked_until;
