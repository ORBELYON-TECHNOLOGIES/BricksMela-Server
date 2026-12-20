-- Indexes for foreign keys that are queried or cascaded (30 Nov 2026 check).
-- Without them each lookup, and each cascading delete of a listing, reads the
-- whole child table. Built CONCURRENTLY: the API keeps running meanwhile.

-- +goose NO TRANSACTION
-- +goose Up
-- Payment confirmation, double-charge review and refunds look payments up by order.
CREATE INDEX CONCURRENTLY IF NOT EXISTS payments_order ON billing.payments (order_id);
-- A listing's leads, and the cascade when a listing is deleted.
CREATE INDEX CONCURRENTLY IF NOT EXISTS leads_listing ON engagement.leads (listing_id);
-- The cascade when a listing is deleted.
CREATE INDEX CONCURRENTLY IF NOT EXISTS recently_viewed_listing ON engagement.recently_viewed (listing_id);
-- A tenant's review of a listing, and account deletion.
CREATE INDEX CONCURRENTLY IF NOT EXISTS reviews_tenant ON engagement.reviews (tenant_id, listing_id);
-- A listing's boosts (Featured), and the cascade.
CREATE INDEX CONCURRENTLY IF NOT EXISTS boosts_listing ON billing.boosts (listing_id);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS billing.boosts_listing;
DROP INDEX CONCURRENTLY IF EXISTS engagement.reviews_tenant;
DROP INDEX CONCURRENTLY IF EXISTS engagement.recently_viewed_listing;
DROP INDEX CONCURRENTLY IF EXISTS engagement.leads_listing;
DROP INDEX CONCURRENTLY IF EXISTS billing.payments_order;
