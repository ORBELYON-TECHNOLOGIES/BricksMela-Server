-- Indexes from the query-plan audit (TestQueryPlans, 30 Nov 2026): every
-- statement the API and workers run was planned with full table reads
-- switched off; these are the large-growing tables that still needed one.
-- Built CONCURRENTLY: the API keeps running meanwhile.

-- +goose NO TRANSACTION
-- +goose Up
-- Staff token refresh finds the session by its current hash (unique index
-- staff_sessions_refresh, migration 00001) or its previous one.
CREATE INDEX CONCURRENTLY IF NOT EXISTS staff_sessions_previous ON admin.staff_sessions (previous_hash) WHERE previous_hash IS NOT NULL;
-- Renewal webhooks find the plan by its provider subscription.
CREATE INDEX CONCURRENTLY IF NOT EXISTS entitlements_subscription ON billing.entitlements (subscription_id) WHERE subscription_id IS NOT NULL;
-- Typed places listed by status, newest first (any status, not only open).
CREATE INDEX CONCURRENTLY IF NOT EXISTS place_requests_status ON catalog.place_requests (status, updated_at DESC);
DROP INDEX CONCURRENTLY IF EXISTS catalog.place_requests_open;
-- A publisher's signed declarations (data export).
CREATE INDEX CONCURRENTLY IF NOT EXISTS signatures_publisher ON declaration.signatures (publisher_id);
-- The daily purge of withdrawn leads (kept small: they are deleted daily).
CREATE INDEX CONCURRENTLY IF NOT EXISTS leads_withdrawn ON engagement.leads (withdrawn_at) WHERE withdrawn_at IS NOT NULL;
-- The daily purge of expired codes.
CREATE INDEX CONCURRENTLY IF NOT EXISTS otps_expires ON identity.otps (expires_at);
-- The daily anonymisation of deleted accounts.
CREATE INDEX CONCURRENTLY IF NOT EXISTS users_deleted ON identity.users (deleted_at) WHERE status = 'deleted';
-- Every listing of a publisher, deleted ones included (moderation history,
-- data export); the partial listings_publisher serves the publisher's own list.
CREATE INDEX CONCURRENTLY IF NOT EXISTS listings_publisher_all ON listing.listings (publisher_id);
-- Confirmed duplicates (BR-34).
CREATE INDEX CONCURRENTLY IF NOT EXISTS listings_duplicate_group ON listing.listings (duplicate_group) WHERE duplicate_group IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS listing.listings_duplicate_group;
DROP INDEX CONCURRENTLY IF EXISTS listing.listings_publisher_all;
DROP INDEX CONCURRENTLY IF EXISTS identity.users_deleted;
DROP INDEX CONCURRENTLY IF EXISTS identity.otps_expires;
DROP INDEX CONCURRENTLY IF EXISTS engagement.leads_withdrawn;
DROP INDEX CONCURRENTLY IF EXISTS declaration.signatures_publisher;
CREATE INDEX CONCURRENTLY IF NOT EXISTS place_requests_open ON catalog.place_requests (updated_at DESC) WHERE status = 'open';
DROP INDEX CONCURRENTLY IF EXISTS catalog.place_requests_status;
DROP INDEX CONCURRENTLY IF EXISTS billing.entitlements_subscription;
DROP INDEX CONCURRENTLY IF EXISTS admin.staff_sessions_previous;
